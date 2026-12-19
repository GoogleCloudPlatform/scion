// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package opencode

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
)

const (
	// maxPartsPerMessage bounds how many session_part rows are accumulated per
	// message so a hostile DB cannot inflate memory or exceed 1 MiB line limits.
	maxPartsPerMessage = 256

	// maxObsResultsPerStep caps tool calls and observation results per ATIF step.
	maxObsResultsPerStep = 64

	// maxFieldTextBytes caps individual text/reasoning/tool-output buffers so
	// encoded ATIF step lines stay well under MaxNormalizerLineBytes (1 MiB).
	maxFieldTextBytes = 256 << 10 // 256 KiB

	// maxValidEpochMillis corresponds to 9999-12-31T23:59:59.999Z.
	maxValidEpochMillis int64 = 253402300799999
)

// errorNameRe mirrors ERROR_NAME_RE in harnesses/opencode/home/.config/opencode/plugins/scion-bridge.js.
var errorNameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,63}$`)

// fatalEmitError wraps an error returned by the downstream Emitter callback
// (which must terminate Convert rather than triggering generation fallback).
type fatalEmitError struct {
	err error
}

func (e *fatalEmitError) Error() string { return e.err.Error() }
func (e *fatalEmitError) Unwrap() error { return e.err }

func isFatalEmitError(err error, dst **fatalEmitError) bool {
	return errors.As(err, dst)
}

type sessionRow struct {
	id            string
	parentID      string
	forkSessionID string
	forkBoundary  string
	version       string
	modelRaw      string
	agent         string
	timeCreated   int64
}

type forkBoundarySpec struct {
	Type      kit.FlexString `json:"type"`
	MessageID kit.FlexString `json:"messageID"`
}

type partRow struct {
	ordinal  int64
	partType string
	callID   string
	data     string
}

type messageAccum struct {
	sessionID   string
	msgID       string
	msgType     string
	seq         int64
	timeCreated int64
	data        string
	parts       []partRow
}

// decodeSnapshotDB decodes one validated OpenCode 2.x SQLite snapshot using:
//   - Pass 1: tiny session_v2 metadata scan + optional fork-boundary resolution.
//   - Pass 2: single ordered LEFT JOIN cursor over session_v2 / session_message /
//     session_part, keeping O(1) Go heap per message and calling Ensure in exact
//     first-emission order.
func decodeSnapshotDB(
	ctx context.Context,
	db *sql.DB,
	relPath string,
	harnessVersion string,
	sink *snapshotSink,
	pendingErrors *[]string,
	firstDBVersion *string,
	emittedAny *bool,
) error {
	// Pass 1: Read session_v2 metadata. Do NOT call em.Sessions().Ensure here
	// so SessionTracker Ensure order matches Pass 2 first-emission order.
	sessRows, err := db.QueryContext(ctx, `
		SELECT id, parent_id, fork_session_id, fork_boundary, version, model, agent, time_created
		FROM session_v2
		ORDER BY time_created ASC, id ASC
	`)
	if err != nil {
		return fmt.Errorf("query session_v2: %w", err)
	}

	sessionsByID := make(map[string]sessionRow)
	var forkedSessions []sessionRow
	for sessRows.Next() {
		if err := ctx.Err(); err != nil {
			_ = sessRows.Close()
			return err
		}
		var (
			rawID, rawParent, rawForkSID, rawForkBound, rawVer, rawModel, rawAgent, rawCreated any
		)
		if err := sessRows.Scan(&rawID, &rawParent, &rawForkSID, &rawForkBound, &rawVer, &rawModel, &rawAgent, &rawCreated); err != nil {
			_ = sessRows.Close()
			return fmt.Errorf("scan session_v2: %w", err)
		}
		row := sessionRow{
			id:            anyToString(rawID),
			parentID:      strings.TrimSpace(anyToString(rawParent)),
			forkSessionID: strings.TrimSpace(anyToString(rawForkSID)),
			forkBoundary:  strings.TrimSpace(anyToString(rawForkBound)),
			version:       strings.TrimSpace(anyToString(rawVer)),
			modelRaw:      strings.TrimSpace(anyToString(rawModel)),
			agent:         strings.TrimSpace(anyToString(rawAgent)),
			timeCreated:   anyToInt64(rawCreated),
		}
		if row.version != "" && *firstDBVersion == "" {
			*firstDBVersion = row.version
		}
		sessionsByID[row.id] = row
		if row.forkSessionID != "" {
			forkedSessions = append(forkedSessions, row)
		}
	}
	if err := sessRows.Err(); err != nil {
		_ = sessRows.Close()
		return fmt.Errorf("iterate session_v2: %w", err)
	}
	_ = sessRows.Close()

	// Resolve fork boundaries in one bounded scan when any forked session exists.
	copiedMaxSeq, hasCopiedBoundary, unresolvedFork, err := resolveForkBoundaries(ctx, db, forkedSessions)
	if err != nil {
		return err
	}

	// Pass 2: Single streaming cursor over sessions, messages, and parts.
	rows, err := db.QueryContext(ctx, `
		SELECT s.id, m.id, m.type, m.seq, m.time_created, m.data,
		       p.ordinal, p.type, p.call_id, p.data
		FROM session_v2 s
		LEFT JOIN session_message m ON m.session_id = s.id
		LEFT JOIN session_part p ON p.message_id = m.id AND p.session_id = m.session_id
		ORDER BY s.time_created ASC, s.id ASC, m.seq ASC, m.id ASC, p.ordinal ASC
	`)
	if err != nil {
		return fmt.Errorf("query session stream: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (
		hasCurSess      bool
		curRawSID       string
		curSess         *kit.Session
		curSessRow      sessionRow
		curSessModel    string
		curForceUnverif bool
		curForkOriginID string

		curMsg *messageAccum
	)

	flushCurrentMsg := func() error {
		if curMsg == nil || curSess == nil {
			return nil
		}
		isCopied := hasCopiedBoundary[curMsg.sessionID] && curMsg.seq <= copiedMaxSeq[curMsg.sessionID]
		err := emitMessage(
			sink,
			curSess,
			curMsg,
			curSessModel,
			curForceUnverif,
			isCopied,
			curForkOriginID,
			emittedAny,
		)
		curMsg = nil
		return err
	}

	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var (
			rawSID, rawMID, rawMType, rawMSeq, rawMCreated, rawMData any
			rawPOrd, rawPType, rawPCallID, rawPData                  any
		)
		if err := rows.Scan(
			&rawSID, &rawMID, &rawMType, &rawMSeq, &rawMCreated, &rawMData,
			&rawPOrd, &rawPType, &rawPCallID, &rawPData,
		); err != nil {
			return fmt.Errorf("scan session stream: %w", err)
		}

		sid := anyToString(rawSID)
		if !hasCurSess || sid != curRawSID {
			if err := flushCurrentMsg(); err != nil {
				return err
			}
			hasCurSess = true
			curRawSID = sid
			curSessRow = sessionsByID[sid]

			isSub := curSessRow.parentID != ""
			var parentNorm, subID string
			if isSub {
				parentNorm = sink.sessions().NormalizeID(curSessRow.parentID)
				subID = kit.CapIdentifier(sid, kit.DefaultMaxIdentifierBytes)
			}
			curSess = sink.sessions().Ensure(sid, relPath, isSub, parentNorm, subID)
			curForkOriginID = ""
			if curSessRow.forkSessionID != "" {
				curForkOriginID = sink.sessions().NormalizeID(curSessRow.forkSessionID)
			}

			// Attach any pending failed-generation errors to the first ensured session.
			if pendingErrors != nil && len(*pendingErrors) > 0 {
				for _, msg := range *pendingErrors {
					curSess.RecordParseError(msg)
				}
				*pendingErrors = nil
			}
			if unresolvedFork[sid] {
				curSess.AddStat("fork_boundary_unresolved", 1)
			}

			ver := kit.FirstNonEmpty(strings.TrimSpace(harnessVersion), curSessRow.version)
			curForceUnverif = ver != "" && !kit.IsTestedHarnessVersion(ver, testedOpencodeVersionPatterns)
			curSessModel = parseModelRaw([]byte(curSessRow.modelRaw))
			if curSessModel != "" && curSess.DefaultModel == "" {
				curSess.DefaultModel = kit.CapIdentifier(curSessModel, kit.DefaultMaxIdentifierBytes)
			}
		}

		// Empty session (no messages yet): session is ensured, move on.
		if rawMID == nil {
			continue
		}
		mid := anyToString(rawMID)

		if curMsg == nil || curMsg.msgID != mid {
			if err := flushCurrentMsg(); err != nil {
				return err
			}
			curMsg = &messageAccum{
				sessionID:   sid,
				msgID:       mid,
				msgType:     strings.TrimSpace(anyToString(rawMType)),
				seq:         anyToInt64(rawMSeq),
				timeCreated: anyToInt64(rawMCreated),
				data:        anyToString(rawMData),
			}
		}

		if rawPOrd != nil && len(curMsg.parts) < maxPartsPerMessage {
			curMsg.parts = append(curMsg.parts, partRow{
				ordinal:  anyToInt64(rawPOrd),
				partType: strings.TrimSpace(anyToString(rawPType)),
				callID:   strings.TrimSpace(anyToString(rawPCallID)),
				data:     anyToString(rawPData),
			})
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate session stream: %w", err)
	}
	return flushCurrentMsg()
}

// resolveForkBoundaries performs one bounded scan over session_message (only
// when forked sessions exist) to determine the copied pre-fork sequence
// boundary for each forked session:
//  1. Primary: fork_boundary {"type":"through","messageID":"<id>"} matched on
//     origin session (fork_session_id, messageID) -> copied if seq <= origin_seq.
//  2. Fallback: synthetic fork notice row in forked session
//     (id == "msg_fork_notice_<sid>" or type == "synthetic" with
//     data.description == "Fork notice") -> copied if seq < fork_notice_seq.
func resolveForkBoundaries(
	ctx context.Context,
	db *sql.DB,
	forkedSessions []sessionRow,
) (copiedMaxSeq map[string]int64, hasBoundary map[string]bool, unresolved map[string]bool, err error) {
	copiedMaxSeq = make(map[string]int64)
	hasBoundary = make(map[string]bool)
	unresolved = make(map[string]bool)
	if len(forkedSessions) == 0 {
		return copiedMaxSeq, hasBoundary, unresolved, nil
	}

	type originKey struct {
		sessionID string
		msgID     string
	}
	neededOrigin := make(map[originKey]bool)
	forkOriginKey := make(map[string]originKey)
	forkSet := make(map[string]bool, len(forkedSessions))

	for _, fs := range forkedSessions {
		forkSet[fs.id] = true
		if fs.forkBoundary != "" {
			var spec forkBoundarySpec
			if kit.DecodeJSONObjectIfObject([]byte(fs.forkBoundary), &spec) {
				if strings.TrimSpace(string(spec.Type)) == "through" && strings.TrimSpace(string(spec.MessageID)) != "" {
					ok := originKey{
						sessionID: fs.forkSessionID,
						msgID:     strings.TrimSpace(string(spec.MessageID)),
					}
					neededOrigin[ok] = true
					forkOriginKey[fs.id] = ok
				}
			}
		}
	}

	originSeq := make(map[originKey]int64)
	exactForkNoticeSeq := make(map[string]int64)
	hasExactForkNotice := make(map[string]bool)
	descForkNoticeSeq := make(map[string]int64)
	hasDescForkNotice := make(map[string]bool)

	rows, qerr := db.QueryContext(ctx, `SELECT session_id, id, type, seq, data FROM session_message`)
	if qerr != nil {
		return nil, nil, nil, fmt.Errorf("query session_message for fork boundaries: %w", qerr)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		if cerr := ctx.Err(); cerr != nil {
			return nil, nil, nil, cerr
		}
		var rawSID, rawID, rawType, rawSeq, rawData any
		if serr := rows.Scan(&rawSID, &rawID, &rawType, &rawSeq, &rawData); serr != nil {
			return nil, nil, nil, fmt.Errorf("scan session_message for fork boundaries: %w", serr)
		}
		sid := anyToString(rawSID)
		mid := anyToString(rawID)
		seq := anyToInt64(rawSeq)

		ok := originKey{sessionID: sid, msgID: mid}
		if neededOrigin[ok] {
			originSeq[ok] = seq
		}

		if forkSet[sid] {
			if mid == "msg_fork_notice_"+sid {
				if !hasExactForkNotice[sid] || seq > exactForkNoticeSeq[sid] {
					exactForkNoticeSeq[sid] = seq
					hasExactForkNotice[sid] = true
				}
			} else if strings.TrimSpace(anyToString(rawType)) == "synthetic" {
				var synth struct {
					Description kit.FlexString `json:"description"`
				}
				if kit.DecodeJSONObjectIfObject([]byte(anyToString(rawData)), &synth) &&
					strings.EqualFold(strings.TrimSpace(string(synth.Description)), "Fork notice") {
					if !hasDescForkNotice[sid] || seq > descForkNoticeSeq[sid] {
						descForkNoticeSeq[sid] = seq
						hasDescForkNotice[sid] = true
					}
				}
			}
		}
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, nil, nil, fmt.Errorf("iterate session_message for fork boundaries: %w", rerr)
	}

	for _, fs := range forkedSessions {
		if ok, hasSpec := forkOriginKey[fs.id]; hasSpec {
			if seq, found := originSeq[ok]; found {
				copiedMaxSeq[fs.id] = seq
				hasBoundary[fs.id] = true
				continue
			}
		}
		var (
			noticeSeq int64
			hasNotice bool
		)
		if hasExactForkNotice[fs.id] {
			noticeSeq = exactForkNoticeSeq[fs.id]
			hasNotice = true
		} else if hasDescForkNotice[fs.id] {
			noticeSeq = descForkNoticeSeq[fs.id]
			hasNotice = true
		}
		if hasNotice {
			if noticeSeq > math.MinInt64 {
				copiedMaxSeq[fs.id] = noticeSeq - 1
				hasBoundary[fs.id] = true
			}
			continue
		}
		unresolved[fs.id] = true
	}

	return copiedMaxSeq, hasBoundary, unresolved, nil
}

type msgTimeJSON struct {
	Created   kit.FlexInt64Ptr `json:"created"`
	Completed kit.FlexInt64Ptr `json:"completed"`
}

type userMsgJSON struct {
	Time msgTimeJSON    `json:"time"`
	Text kit.FlexString `json:"text"`
}

type syntheticMetaJSON struct {
	Source  kit.FlexString `json:"source"`
	ChildID kit.FlexString `json:"childID"`
	Agent   kit.FlexString `json:"agent"`
	State   kit.FlexString `json:"state"`
}

type syntheticMsgJSON struct {
	Time        msgTimeJSON     `json:"time"`
	Text        kit.FlexString  `json:"text"`
	Description kit.FlexString  `json:"description"`
	Metadata    json.RawMessage `json:"metadata"`
}

type tokenCacheJSON struct {
	Read  kit.FlexInt64Ptr `json:"read"`
	Write kit.FlexInt64Ptr `json:"write"`
}

type tokensJSON struct {
	Input     kit.FlexInt64Ptr `json:"input"`
	Output    kit.FlexInt64Ptr `json:"output"`
	Reasoning kit.FlexInt64Ptr `json:"reasoning"`
	Cache     json.RawMessage  `json:"cache"`
}

type errorObjJSON struct {
	Type   kit.FlexString   `json:"type"`
	Status kit.FlexInt64Ptr `json:"status"`
	// Intentionally do NOT decode message, response, headers, or URLs (secret safety).
}

type assistantMsgJSON struct {
	Time   msgTimeJSON        `json:"time"`
	Model  json.RawMessage    `json:"model"`
	Finish kit.FlexString     `json:"finish"`
	Cost   kit.FlexFloat64Ptr `json:"cost"`
	Tokens json.RawMessage    `json:"tokens"`
	Error  json.RawMessage    `json:"error"`
}

type partTextJSON struct {
	Text kit.FlexString `json:"text"`
}

type toolPartJSON struct {
	ID    kit.FlexString  `json:"id"`
	Name  kit.FlexString  `json:"name"`
	State json.RawMessage `json:"state"`
}

type toolStateJSON struct {
	Status   kit.FlexString  `json:"status"`
	Input    json.RawMessage `json:"input"`
	Content  json.RawMessage `json:"content"`
	Error    json.RawMessage `json:"error"`
	Metadata json.RawMessage `json:"metadata"`
}

type toolContentEntryJSON struct {
	Type kit.FlexString `json:"type"`
	Text kit.FlexString `json:"text"`
}

type toolErrorJSON struct {
	Type    kit.FlexString `json:"type"`
	Message kit.FlexString `json:"message"`
	// Never read response.body.
}

type toolMetadataJSON struct {
	SessionID kit.FlexString `json:"sessionID"`
}

func emitMessage(
	sink *snapshotSink,
	sess *kit.Session,
	msg *messageAccum,
	sessDefaultModel string,
	forceUnverified bool,
	isCopied bool,
	forkOriginID string,
	emittedAny *bool,
) error {
	if sink.isV2() {
		return emitMessageV2(sink, sess, msg, sessDefaultModel, forceUnverified, isCopied, forkOriginID, emittedAny)
	}
	em := sink.em
	switch msg.msgType {
	case "idle":
		return nil

	case "user":
		var d userMsgJSON
		_ = kit.DecodeJSONObjectIfObject([]byte(msg.data), &d)
		text, _ := kit.TruncateText(string(d.Text), maxFieldTextBytes)
		stepTS := firstValidEpochMillis(d.Time.Created.Val, &msg.timeCreated)
		step := atifv18.Step{
			StepID:    em.Sessions().NextStepID(sess.SessionID),
			Timestamp: kit.OptStrPtr(stepTS),
			Source:    "user",
			Message:   atifv18.MessageContent{Text: text},
		}
		if isCopied {
			t := true
			step.IsCopiedContext = &t
		}
		if emittedAny != nil {
			*emittedAny = true
		}
		if err := em.EmitStep(sess.SessionID, &step); err != nil {
			return &fatalEmitError{err: err}
		}
		return nil

	case "synthetic":
		var d syntheticMsgJSON
		_ = kit.DecodeJSONObjectIfObject([]byte(msg.data), &d)
		isForkNotice := msg.msgID == "msg_fork_notice_"+msg.sessionID ||
			strings.EqualFold(strings.TrimSpace(string(d.Description)), "Fork notice")
		rawText := kit.FirstNonEmpty(string(d.Text), string(d.Description))
		text, _ := kit.TruncateText(rawText, maxFieldTextBytes)
		stepTS := firstValidEpochMillis(d.Time.Created.Val, &msg.timeCreated)

		step := atifv18.Step{
			StepID:    em.Sessions().NextStepID(sess.SessionID),
			Timestamp: kit.OptStrPtr(stepTS),
			Source:    "system",
			Message:   atifv18.MessageContent{Text: text},
		}
		if isForkNotice || isCopied {
			t := true
			step.IsCopiedContext = &t
		}
		if kit.HasNonNullJSON(d.Metadata) {
			var meta syntheticMetaJSON
			if kit.DecodeJSONObjectIfObject(d.Metadata, &meta) && strings.TrimSpace(string(meta.Source)) == "subagent" {
				extra := map[string]any{
					"source": "subagent",
				}
				if cid := strings.TrimSpace(string(meta.ChildID)); cid != "" {
					extra["child_session_id"] = em.Sessions().NormalizeID(cid)
				}
				if ag := strings.TrimSpace(string(meta.Agent)); ag != "" {
					extra["agent"] = kit.CapIdentifier(ag, kit.DefaultMaxIdentifierBytes)
				}
				if st := strings.TrimSpace(string(meta.State)); st != "" {
					extra["state"] = kit.CapIdentifier(st, kit.DefaultMaxIdentifierBytes)
				}
				step.Extra = extra
			}
		}
		if emittedAny != nil {
			*emittedAny = true
		}
		if err := em.EmitStep(sess.SessionID, &step); err != nil {
			return &fatalEmitError{err: err}
		}
		return nil

	case "assistant":
		return emitAssistantMessage(sink, sess, msg, sessDefaultModel, forceUnverified, isCopied, emittedAny)

	default:
		sess.AddStat("unknown_message_types", 1)
		return nil
	}
}

type parsedAssistantMsg struct {
	d               assistantMsgJSON
	model           string
	modelSource     string
	finish          string
	isAborted       bool
	isError         bool
	sanitizedErr    string
	inTok           *int64
	outTok          *int64
	cacheRead       *int64
	cacheWrite      *int64
	reasTok         *int64
	contextInput    *int64
	cost            *float64
	hasPositiveCost bool
	unknownUsage    bool
	tokenStatus     string
	dedupeKey       string
	emitUsage       bool
	eventTS         string
}

func parseAssistantEnvelope(
	sess *kit.Session,
	msg *messageAccum,
	sessDefaultModel string,
	forceUnverified bool,
	isCopied bool,
) parsedAssistantMsg {
	var p parsedAssistantMsg
	_ = kit.DecodeJSONObjectIfObject([]byte(msg.data), &p.d)

	// 1. Model resolution cascade (§3.3).
	if msgModel := parseModelRaw(p.d.Model); msgModel != "" {
		p.model = msgModel
		p.modelSource = telemetrycontract.ModelSourceEvent
	} else if sessDefaultModel != "" {
		p.model = sessDefaultModel
		p.modelSource = telemetrycontract.ModelSourceConfigured
	} else {
		p.model = "unknown"
		p.modelSource = telemetrycontract.ModelSourceUnknown
	}
	p.model = kit.CapIdentifier(p.model, kit.DefaultMaxIdentifierBytes)

	// 2. Finish & secret-safe error parsing (§3.5).
	p.finish = strings.TrimSpace(string(p.d.Finish))
	hasErrObj := false
	var errObj errorObjJSON
	if kit.HasNonNullJSON(p.d.Error) {
		hasErrObj = true
		_ = kit.DecodeJSONObjectIfObject(p.d.Error, &errObj)
	}
	p.isAborted = strings.TrimSpace(string(errObj.Type)) == "aborted" || p.finish == "aborted"
	p.isError = !p.isAborted && (p.finish == "error" || hasErrObj)
	if p.isError {
		p.sanitizedErr = sessionErrorText(string(errObj.Type), errObj.Status.Val)
	}

	// 3. Token math (§4.4 A).
	if kit.HasNonNullJSON(p.d.Tokens) {
		var tok tokensJSON
		if kit.DecodeJSONObjectIfObject(p.d.Tokens, &tok) {
			p.inTok = kit.NonNegPtr(tok.Input.Val)
			rawOut := kit.NonNegPtr(tok.Output.Val)
			p.reasTok = kit.NonNegPtr(tok.Reasoning.Val)
			if kit.HasNonNullJSON(tok.Cache) {
				var cache tokenCacheJSON
				if kit.DecodeJSONObjectIfObject(tok.Cache, &cache) {
					p.cacheRead = kit.NonNegPtr(cache.Read.Val)
					p.cacheWrite = kit.NonNegPtr(cache.Write.Val)
				}
			}
			if rawOut != nil {
				reasVal := int64(0)
				if p.reasTok != nil {
					reasVal = *p.reasTok
				}
				sum, ok := checkedAddInt64(*rawOut, reasVal)
				if !ok {
					sess.RecordParseError(fmt.Sprintf("token output+reasoning int64 overflow on message %s", kit.CapIdentifier(msg.msgID, 64)))
					p.inTok, p.outTok, p.cacheRead, p.cacheWrite, p.reasTok = nil, nil, nil, nil, nil
				} else {
					p.outTok = &sum
				}
			}
		}
	}

	// Guard context_input_total (input + cache_read + cache_write) against int64 overflow.
	if p.inTok != nil || p.cacheRead != nil || p.cacheWrite != nil {
		s1, ok1 := checkedAddInt64(kit.PtrVal(p.inTok), kit.PtrVal(p.cacheRead))
		s2, ok2 := checkedAddInt64(s1, kit.PtrVal(p.cacheWrite))
		if !ok1 || !ok2 {
			sess.RecordParseError(fmt.Sprintf("token context_input int64 overflow on message %s", kit.CapIdentifier(msg.msgID, 64)))
			p.inTok, p.outTok, p.cacheRead, p.cacheWrite, p.reasTok = nil, nil, nil, nil, nil
		} else {
			p.contextInput = &s2
		}
	}

	p.cost = p.d.Cost.Val
	p.hasPositiveCost = p.cost != nil && !math.IsNaN(*p.cost) && !math.IsInf(*p.cost, 0) && *p.cost > 0

	presentCount := 0
	allZero := true
	for _, ptr := range []*int64{p.inTok, p.outTok, p.cacheRead, p.cacheWrite, p.reasTok} {
		if ptr != nil {
			presentCount++
			if *ptr != 0 {
				allZero = false
			}
		}
	}
	p.unknownUsage = presentCount == 0 || (allZero && !p.hasPositiveCost)
	if p.unknownUsage {
		p.inTok, p.outTok, p.cacheRead, p.cacheWrite, p.reasTok = nil, nil, nil, nil, nil
		p.contextInput = nil
		p.tokenStatus = telemetrycontract.TokenStatusNotReported
	} else if presentCount == 5 {
		p.tokenStatus = telemetrycontract.TokenStatusReported
	} else {
		p.tokenStatus = telemetrycontract.TokenStatusPartial
	}
	if forceUnverified {
		p.tokenStatus = telemetrycontract.TokenStatusUnverified
	}

	// 4. Determine whether a usage_record will be emitted (§4.4 A).
	p.dedupeKey = kit.BuildDedupeKeyLengthPrefixed(HarnessName, msg.sessionID, msg.msgID)
	p.emitUsage = true
	if isCopied {
		p.emitUsage = false
		sess.AddStat("copied_fork_usage_skipped", 1)
	} else if p.isAborted && p.unknownUsage {
		p.emitUsage = false
	} else if !p.isError && !p.isAborted && p.finish == "" && p.unknownUsage && !p.hasPositiveCost {
		// Incomplete streaming row captured mid-turn.
		p.emitUsage = false
	}

	if p.emitUsage {
		p.eventTS = firstValidEpochMillis(p.d.Time.Completed.Val, p.d.Time.Created.Val, &msg.timeCreated)
		if p.eventTS == "" {
			sess.RecordParseError(fmt.Sprintf("assistant message %s missing valid timestamp; usage_record skipped", kit.CapIdentifier(msg.msgID, 64)))
			p.emitUsage = false
		}
	}
	return p
}

func emitAssistantUsage(sink *snapshotSink, sess *kit.Session, p *parsedAssistantMsg) error {
	if !p.emitUsage {
		return nil
	}
	status := telemetrycontract.UsageRecordStatusOK
	if p.isError || p.isAborted {
		status = telemetrycontract.UsageRecordStatusError
	}

	rec := telemetrycontract.UsageRecordInput{
		SessionID:       sess.SessionID,
		DedupeKey:       p.dedupeKey,
		EventTS:         p.eventTS,
		Model:           p.model,
		ModelSource:     p.modelSource,
		Status:          status,
		Calls:           1,
		Input:           p.inTok,
		Output:          p.outTok,
		CacheRead:       p.cacheRead,
		CacheWrite:      p.cacheWrite,
		Reasoning:       p.reasTok,
		InputDerivation: telemetrycontract.InputDerivationReported,
		TokenStatus:     p.tokenStatus,
		IsSubagent:      sess.IsSubagent,
		SubagentID:      sess.SubagentID,
	}
	applyHarnessCostUSD(&rec, p.cost)

	if err := sink.emitUsage(rec); err != nil {
		return &fatalEmitError{err: err}
	}
	return nil
}

func emitAssistantMessage(
	sink *snapshotSink,
	sess *kit.Session,
	msg *messageAccum,
	sessDefaultModel string,
	forceUnverified bool,
	isCopied bool,
	emittedAny *bool,
) error {
	em := sink.em
	parsed := parseAssistantEnvelope(sess, msg, sessDefaultModel, forceUnverified, isCopied)
	d := parsed.d
	model := parsed.model
	modelSource := parsed.modelSource
	finish := parsed.finish
	isAborted := parsed.isAborted
	isError := parsed.isError
	sanitizedErr := parsed.sanitizedErr
	inTok := parsed.inTok
	outTok := parsed.outTok
	cacheRead := parsed.cacheRead
	cacheWrite := parsed.cacheWrite
	reasTok := parsed.reasTok
	contextInput := parsed.contextInput
	cost := parsed.cost
	hasPositiveCost := parsed.hasPositiveCost
	unknownUsage := parsed.unknownUsage
	tokenStatus := parsed.tokenStatus
	dedupeKey := parsed.dedupeKey
	emitUsage := parsed.emitUsage

	// 5. Build ATIF-v1.8 agent step (§4.4 B).
	var (
		textParts      []string
		reasoningParts []string
		toolCalls      []atifv18.ToolCall
		obsResults     []atifv18.ObservationResult
	)
	for _, p := range msg.parts {
		switch p.partType {
		case "text":
			var pt partTextJSON
			if kit.DecodeJSONObjectIfObject([]byte(p.data), &pt) && string(pt.Text) != "" {
				textParts = append(textParts, string(pt.Text))
			}
		case "reasoning":
			// Only read text; never read native.signature or native.thoughtSignature.
			var pr partTextJSON
			if kit.DecodeJSONObjectIfObject([]byte(p.data), &pr) && string(pr.Text) != "" {
				reasoningParts = append(reasoningParts, string(pr.Text))
			}
		case "tool":
			if len(toolCalls) >= maxObsResultsPerStep {
				continue
			}
			var tp toolPartJSON
			_ = kit.DecodeJSONObjectIfObject([]byte(p.data), &tp)

			callID := kit.CapIdentifier(
				kit.FirstNonEmpty(p.callID, strings.TrimSpace(string(tp.ID)), fmt.Sprintf("%s:p%d", msg.msgID, p.ordinal)),
				kit.DefaultMaxIdentifierBytes,
			)
			fnName := kit.CapIdentifier(
				kit.FirstNonEmpty(strings.TrimSpace(string(tp.Name)), "unknown"),
				kit.DefaultMaxIdentifierBytes,
			)
			args := map[string]any{}
			var st toolStateJSON
			if kit.HasNonNullJSON(tp.State) && kit.DecodeJSONObjectIfObject(tp.State, &st) {
				if kit.HasNonNullJSON(st.Input) {
					var decodedArgs map[string]any
					if kit.DecodeJSONObjectIfObject(st.Input, &decodedArgs) && decodedArgs != nil {
						args = decodedArgs
					}
				}
			}

			toolCalls = append(toolCalls, atifv18.ToolCall{
				ToolCallID:   callID,
				FunctionName: fnName,
				Arguments:    args,
			})

			status := strings.TrimSpace(string(st.Status))
			var obsContent string
			hasObs := false
			switch status {
			case "completed":
				hasObs = true
				var entries []toolContentEntryJSON
				if kit.HasNonNullJSON(st.Content) && kit.DecodeJSONArrayIfArray(st.Content, &entries) {
					var pieces []string
					for _, e := range entries {
						if string(e.Text) != "" {
							pieces = append(pieces, string(e.Text))
						}
					}
					obsContent = strings.Join(pieces, "\n")
				}
			case "error":
				hasObs = true
				var te toolErrorJSON
				if kit.HasNonNullJSON(st.Error) {
					_ = kit.DecodeJSONObjectIfObject(st.Error, &te)
				}
				obsContent = kit.FirstNonEmpty(strings.TrimSpace(string(te.Message)), strings.TrimSpace(string(te.Type)), "tool error")
			}

			var subRefs []atifv18.SubagentTrajectoryRef
			if strings.TrimSpace(string(tp.Name)) == "subagent" && kit.HasNonNullJSON(st.Metadata) {
				var tm toolMetadataJSON
				if kit.DecodeJSONObjectIfObject(st.Metadata, &tm) {
					if childSID := strings.TrimSpace(string(tm.SessionID)); childSID != "" {
						canonicalChild := em.Sessions().NormalizeID(childSID)
						subRefs = []atifv18.SubagentTrajectoryRef{{SessionID: &canonicalChild}}
						hasObs = true
					}
				}
			}

			if hasObs {
				callIDCopy := callID
				truncObs, _ := kit.TruncateText(obsContent, maxFieldTextBytes)
				res := atifv18.ObservationResult{
					SourceCallID:          &callIDCopy,
					SubagentTrajectoryRef: subRefs,
				}
				if truncObs != "" || len(subRefs) == 0 {
					res.Content = &atifv18.MessageContent{Text: truncObs}
				}
				obsResults = append(obsResults, res)
			}
		}
	}

	msgText := strings.Join(textParts, "\n")
	reasText := strings.Join(reasoningParts, "\n")
	if msgText == "" && len(toolCalls) == 0 {
		if isAborted && reasText == "" {
			msgText = "[aborted]"
		} else if isError {
			msgText = sanitizedErr
		}
	}
	msgText, _ = kit.TruncateText(msgText, maxFieldTextBytes)
	reasText, _ = kit.TruncateText(reasText, maxFieldTextBytes)

	stepTS := firstValidEpochMillis(d.Time.Created.Val, &msg.timeCreated)
	step := atifv18.Step{
		StepID:           em.Sessions().NextStepID(sess.SessionID),
		Timestamp:        kit.OptStrPtr(stepTS),
		Source:           "agent",
		Message:          atifv18.MessageContent{Text: msgText},
		ReasoningContent: kit.OptStrPtr(reasText),
		ToolCalls:        toolCalls,
	}
	if modelSource != telemetrycontract.ModelSourceUnknown {
		mCopy := model
		step.ModelName = &mCopy
	}
	if len(obsResults) > 0 {
		step.Observation = &atifv18.Observation{Results: obsResults}
	}
	if isCopied {
		t := true
		step.IsCopiedContext = &t
	}
	if finish != "" || isError {
		step.Extra = kit.EnsureExtraMap(step.Extra)
		if finish != "" {
			step.Extra["finish"] = kit.CapIdentifier(finish, kit.DefaultMaxIdentifierBytes)
		}
		if isError {
			step.Extra["error"] = sanitizedErr
		}
	}

	// Populate ATIF Step.Metrics ONLY when !isCopied and tokens/cost are present (§3.1, §4.4 B).
	if !isCopied && (!unknownUsage || hasPositiveCost) {
		m := &atifv18.Metrics{
			PromptTokens:     contextInput,
			CompletionTokens: outTok,
			CachedTokens:     cacheRead,
		}
		if hasPositiveCost {
			cVal := *cost
			m.CostUSD = &cVal
		}
		scionExtra := map[string]any{
			"input_derivation": telemetrycontract.InputDerivationReported,
			"token_status":     tokenStatus,
		}
		if inTok != nil {
			scionExtra["input"] = *inTok
		}
		if outTok != nil {
			scionExtra["output"] = *outTok
		}
		if cacheRead != nil {
			scionExtra["cache_read"] = *cacheRead
		}
		if cacheWrite != nil {
			scionExtra["cache_write"] = *cacheWrite
		}
		if reasTok != nil {
			scionExtra["reasoning"] = *reasTok
		}
		if emitUsage {
			scionExtra["dedupe_key"] = dedupeKey
		}
		m.Extra = map[string]any{"scion": scionExtra}
		step.Metrics = m
	}

	if emittedAny != nil {
		*emittedAny = true
	}
	if err := em.EmitStep(sess.SessionID, &step); err != nil {
		return &fatalEmitError{err: err}
	}

	// 6. Emit usage_record (§3.7, §4.4 A).
	return emitAssistantUsage(sink, sess, &parsed)
}

// applyHarnessCostUSD populates ReportedCostMicros, ReportedCostCurrency ("USD"),
// and ReportedCostSource ("harness") when costUSD is finite and strictly > 0.
// When absent, <= 0, NaN, or Inf, all three fields remain unset to preserve the
// tri-field invariant.
func applyHarnessCostUSD(rec *telemetrycontract.UsageRecordInput, costUSD *float64) {
	if rec == nil || costUSD == nil || math.IsNaN(*costUSD) || math.IsInf(*costUSD, 0) || *costUSD <= 0 {
		return
	}
	scaled := math.Round(*costUSD * 1e6)
	if math.IsNaN(scaled) || math.IsInf(scaled, 0) || scaled <= 0 || scaled >= float64(math.MaxInt64) {
		return
	}
	micros := int64(scaled)
	rec.ReportedCostMicros = &micros
	rec.ReportedCostCurrency = "USD"
	rec.ReportedCostSource = "harness"
}

// parseModelRaw decodes an OpenCode model field which may be either a JSON
// object {"id":"...","providerID":"..."} or a plain JSON string.
// Returns "${providerID}/${id}" when both are non-empty, or bare id otherwise.
func parseModelRaw(raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return strings.TrimSpace(s)
		}
		return ""
	}
	if trimmed[0] == '{' {
		var obj struct {
			ID         kit.FlexString `json:"id"`
			ProviderID kit.FlexString `json:"providerID"`
		}
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return ""
		}
		id := strings.TrimSpace(string(obj.ID))
		prov := strings.TrimSpace(string(obj.ProviderID))
		if id == "" {
			return ""
		}
		if prov != "" {
			return prov + "/" + id
		}
		return id
	}
	return ""
}

// sessionErrorText formats an OpenCode 2.x structured error object into a
// secret-safe summary mirroring scion-bridge.js:125-139 verbatim.
func sessionErrorText(rawType string, status *int64) string {
	trimmed := strings.TrimSpace(rawType)
	name := "session error"
	if errorNameRe.MatchString(trimmed) {
		name = trimmed
	}
	if status != nil && *status >= 100 && *status <= 599 {
		return fmt.Sprintf("%s (status %d)", name, *status)
	}
	return name
}

// formatEpochMillisStrict formats a positive Unix epoch-ms timestamp within
// (0, maxValidEpochMillis] as canonical UTC RFC3339Nano, validated through
// kit.NormalizeTimestampStrict. Returns "" on invalid/out-of-range values.
func formatEpochMillisStrict(ms int64) string {
	if ms <= 0 || ms > maxValidEpochMillis {
		return ""
	}
	t := time.UnixMilli(ms).UTC()
	if t.Year() < 1 || t.Year() > 9999 {
		return ""
	}
	return kit.NormalizeTimestampStrict(t.Format(time.RFC3339Nano))
}

func firstValidEpochMillis(candidates ...*int64) string {
	for _, c := range candidates {
		if c == nil {
			continue
		}
		if ts := formatEpochMillisStrict(*c); ts != "" {
			return ts
		}
	}
	return ""
}

func checkedAddInt64(a, b int64) (int64, bool) {
	if a < 0 || b < 0 {
		return 0, false
	}
	if a > math.MaxInt64-b {
		return 0, false
	}
	return a + b, true
}

func anyToString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return fmt.Sprint(x)
	}
}

func anyToInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || x > float64(math.MaxInt64) || x < float64(math.MinInt64) {
			return 0
		}
		return int64(x)
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		if err != nil {
			return 0
		}
		return n
	case []byte:
		n, err := strconv.ParseInt(strings.TrimSpace(string(x)), 10, 64)
		if err != nil {
			return 0
		}
		return n
	default:
		return 0
	}
}
