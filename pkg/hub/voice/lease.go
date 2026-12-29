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

package voice

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const playbackLeaseVerifyMarginMs = 2000

// playbackLeaseController manages single-device automatic speech ownership and
// per-item presentation attempts for one Voice Mode WebSocket connection.
type playbackLeaseController struct {
	mu             sync.Mutex
	store          ContinuityStore
	userID         string
	deviceID       string
	installationID string
	continuationID string
	hubInstanceID  string
	ttl            time.Duration
	clock          func() time.Time
	publish        func(ownerUserID string, hint ContinuityHint)
	logger         *slog.Logger

	owner                   bool
	generation              int64
	expiresAtMs             int64
	degraded                bool
	hintDirty               bool
	passiveEligible         bool
	activeAttemptID         string
	activeAttemptMsgID      string
	activeAttemptPlaybackID string
	activeAttemptGeneration uint64
}

func newPlaybackLeaseController(
	st ContinuityStore,
	userID, deviceID, installationID, continuationID, hubInstanceID string,
	ttl time.Duration,
	clock func() time.Time,
	publish func(ownerUserID string, hint ContinuityHint),
	logger *slog.Logger,
) *playbackLeaseController {
	if ttl <= 0 {
		ttl = DefaultPlaybackLeaseTTL
	}
	if clock == nil {
		clock = time.Now
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &playbackLeaseController{
		store:          st,
		userID:         userID,
		deviceID:       deviceID,
		installationID: installationID,
		continuationID: continuationID,
		hubInstanceID:  hubInstanceID,
		ttl:            ttl,
		clock:          clock,
		publish:        publish,
		logger:         logger,
	}
}

func (c *playbackLeaseController) Enabled() bool {
	return c != nil && c.store != nil
}

func (c *playbackLeaseController) DeviceID() string {
	if c == nil {
		return ""
	}
	return c.deviceID
}

func (c *playbackLeaseController) InstallationID() string {
	if c == nil {
		return ""
	}
	return c.installationID
}

func (c *playbackLeaseController) Status() (owner bool, generation int64, degraded bool) {
	if c == nil {
		return true, 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.owner, c.generation, c.degraded
}

// InitOnHello negotiates initial playback lease ownership on session.hello.
// Under SubprotocolV1Ext:
//   - claimPlayback == true forces takeover (explicit user gesture).
//   - claimPlayback == false passively claims an expired lease ONLY when
//     visible && audioReady (#12549 Ask #4).
//
// On legacy subprotocols (extNegotiated == false), passive attach behaves like
// a visible/audio-ready single-tab client (forceTakeover == false).
func (c *playbackLeaseController) InitOnHello(ctx context.Context, extNegotiated, claimPlayback, visible, audioReady bool) (owner bool, generation int64, degraded bool) {
	if !c.Enabled() {
		c.mu.Lock()
		c.owner = true
		c.mu.Unlock()
		return true, 0, false
	}

	c.mu.Lock()
	c.passiveEligible = visible && audioReady
	c.mu.Unlock()

	if claimPlayback {
		acquired, gen, err := c.Claim(ctx, true)
		if err != nil {
			return false, gen, true
		}
		c.abandonStaleAttempts(ctx, gen)
		return acquired, gen, false
	}

	if !extNegotiated || (visible && audioReady) {
		acquired, gen, err := c.Claim(ctx, false)
		if err != nil {
			return false, gen, true
		}
		if acquired {
			c.abandonStaleAttempts(ctx, gen)
		}
		return acquired, gen, false
	}

	// Passive hidden or not-audio-ready tab under scion.voice.v1.ext: never
	// claim a lease, only read current status for fencing.
	status, err := c.store.GetPlaybackLeaseStatus(ctx, c.userID, c.deviceID)
	if err != nil {
		c.logger.Warn("voice playback lease status check failed on hello",
			"user_id", c.userID,
			"error", err,
		)
		c.mu.Lock()
		c.owner = false
		c.expiresAtMs = 0
		c.degraded = true
		c.mu.Unlock()
		return false, 0, true
	}
	c.mu.Lock()
	c.owner = false
	c.generation = status.Generation
	c.expiresAtMs = 0
	c.degraded = false
	c.mu.Unlock()
	if !status.ActiveElsewhere {
		// No live lease anywhere: abandon any orphaned started attempts so
		// reconnect cards surface "Play again" truthfully.
		c.abandonStaleAttempts(ctx, 0)
	}
	return false, status.Generation, false
}

func (c *playbackLeaseController) abandonStaleAttempts(ctx context.Context, beforeGen int64) {
	if !c.Enabled() {
		return
	}
	if _, err := c.store.AbandonStalePlaybackAttempts(ctx, c.userID, beforeGen); err != nil {
		c.logger.Warn("voice abandon stale playback attempts failed",
			"user_id", c.userID,
			"before_generation", beforeGen,
			"error", err,
		)
	}
}

// Claim attempts to acquire (or explicitly take over) the user's playback lease.
func (c *playbackLeaseController) Claim(ctx context.Context, forceTakeover bool) (bool, int64, error) {
	if !c.Enabled() {
		return true, 0, nil
	}
	res, err := c.store.ClaimPlaybackLease(ctx, c.userID, c.deviceID, c.continuationID, c.hubInstanceID, c.ttl, forceTakeover)
	if err != nil {
		c.logger.Warn("voice playback lease claim failed",
			"user_id", c.userID,
			"force_takeover", forceTakeover,
			"error", err,
		)
		c.mu.Lock()
		c.owner = false
		c.expiresAtMs = 0
		c.degraded = true
		gen := c.generation
		c.mu.Unlock()
		return false, gen, err
	}

	c.mu.Lock()
	c.owner = res.Acquired
	c.generation = res.Generation
	if res.Acquired {
		c.expiresAtMs = res.ExpiresAtMs
	} else {
		c.expiresAtMs = 0
	}
	c.degraded = false
	c.hintDirty = false
	c.mu.Unlock()

	if res.Acquired && c.publish != nil {
		c.publish(c.userID, ContinuityHint{
			Kind:       "lease_changed",
			Generation: res.Generation,
		})
	}
	return res.Acquired, res.Generation, nil
}

// Release voluntarily releases the playback lease if currently held by this
// connection, preserving monotonic generation in the DB.
func (c *playbackLeaseController) Release(ctx context.Context) (int64, bool) {
	if !c.Enabled() {
		return 0, false
	}
	c.mu.Lock()
	wasOwner := c.owner
	gen := c.generation
	c.owner = false
	c.expiresAtMs = 0
	c.hintDirty = false
	c.passiveEligible = false
	c.mu.Unlock()

	if !wasOwner {
		return gen, false
	}
	if err := c.store.ReleasePlaybackLease(ctx, c.userID, c.deviceID, gen); err != nil {
		c.logger.Warn("voice playback lease release failed",
			"user_id", c.userID,
			"generation", gen,
			"error", err,
		)
	}
	if c.publish != nil {
		c.publish(c.userID, ContinuityHint{
			Kind:       "lease_changed",
			Generation: gen,
		})
	}
	return gen, true
}

// SetPassiveEligible updates whether this connection is eligible to passively
// claim an expired playback lease (requires visible && audio_ready).
func (c *playbackLeaseController) SetPassiveEligible(eligible bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.passiveEligible = eligible
	c.mu.Unlock()
}

// TryPassiveReclaim attempts a non-forced claim when the connection is not the
// current owner but is visible and audio-ready, allowing a passive tab to
// regain playback ownership after a prior holder's lease expires or is released.
func (c *playbackLeaseController) TryPassiveReclaim(ctx context.Context) (bool, int64) {
	if !c.Enabled() {
		return false, 0
	}
	c.mu.Lock()
	eligible := !c.owner && c.passiveEligible
	gen := c.generation
	c.mu.Unlock()
	if !eligible {
		return false, gen
	}
	acquired, newGen, err := c.Claim(ctx, false)
	if err != nil || !acquired {
		return false, newGen
	}
	c.abandonStaleAttempts(ctx, newGen)
	return true, newGen
}

// Renew extends an active playback lease. Returns lost == true if ownership
// was lost (taken over, expired, or storage unavailable).
func (c *playbackLeaseController) Renew(ctx context.Context) (lost bool, generation int64, reason string) {
	if !c.Enabled() {
		return false, 0, ""
	}
	c.mu.Lock()
	if !c.owner {
		gen := c.generation
		c.mu.Unlock()
		return false, gen, ""
	}
	gen := c.generation
	c.mu.Unlock()

	newExpMs, err := c.store.RenewPlaybackLease(ctx, c.userID, c.deviceID, gen, c.ttl)
	if err == nil {
		c.mu.Lock()
		if c.owner && c.generation == gen {
			c.expiresAtMs = newExpMs
			c.degraded = false
			c.hintDirty = false
		}
		c.mu.Unlock()
		return false, gen, ""
	}

	if errors.Is(err, store.ErrVoicePlaybackLeaseLost) {
		reason := "expired"
		latestGen := gen
		if st, stErr := c.store.GetPlaybackLeaseStatus(ctx, c.userID, c.deviceID); stErr == nil {
			if st.Generation > latestGen {
				latestGen = st.Generation
			}
			if st.ActiveElsewhere || st.Generation > gen {
				reason = "taken_over"
			}
		}
		c.mu.Lock()
		if c.generation == gen {
			c.owner = false
			c.expiresAtMs = 0
			c.generation = latestGen
			c.hintDirty = false
		}
		c.mu.Unlock()
		return true, latestGen, reason
	}

	c.logger.Warn("voice playback lease renew failed",
		"user_id", c.userID,
		"generation", gen,
		"error", err,
	)
	c.mu.Lock()
	if c.generation == gen {
		c.owner = false
		c.expiresAtMs = 0
		c.degraded = true
	}
	c.mu.Unlock()
	return true, gen, "storage_unavailable"
}

// VerifyForSynthesis verifies live DB lease ownership before TTS synthesis
// begins (Gate 1 in §4.4).
func (c *playbackLeaseController) VerifyForSynthesis(ctx context.Context) (ok bool, lostNow bool, generation int64, reason string) {
	if !c.Enabled() {
		return true, false, 0, ""
	}
	c.mu.Lock()
	if !c.owner {
		gen := c.generation
		c.mu.Unlock()
		return false, false, gen, "active_elsewhere"
	}
	gen := c.generation
	c.mu.Unlock()

	valid, err := c.store.VerifyPlaybackLease(ctx, c.userID, c.deviceID, gen)
	if err == nil && valid {
		c.mu.Lock()
		if c.generation == gen {
			c.hintDirty = false
		}
		c.mu.Unlock()
		return true, false, gen, ""
	}

	reason = "expired"
	latestGen := gen
	if err != nil {
		c.logger.Warn("voice playback lease verify failed",
			"user_id", c.userID,
			"generation", gen,
			"error", err,
		)
		reason = "storage_unavailable"
	} else if st, stErr := c.store.GetPlaybackLeaseStatus(ctx, c.userID, c.deviceID); stErr == nil {
		if st.Generation > latestGen {
			latestGen = st.Generation
		}
		if st.ActiveElsewhere || st.Generation > gen {
			reason = "taken_over"
		}
	}

	c.mu.Lock()
	if c.generation == gen {
		c.owner = false
		c.expiresAtMs = 0
		c.generation = latestGen
		c.hintDirty = false
		if err != nil {
			c.degraded = true
		}
	}
	c.mu.Unlock()
	return false, true, latestGen, reason
}

// VerifyForFrameRelease checks local lease freshness before releasing audio
// frames in flushOutbound (Gate 2 in §4.4), re-checking the DB whenever a
// lease_changed hint arrived or expiry is within 2 seconds.
func (c *playbackLeaseController) VerifyForFrameRelease(ctx context.Context) (ok bool, lostNow bool, generation int64, reason string) {
	if !c.Enabled() {
		return true, false, 0, ""
	}
	c.mu.Lock()
	if !c.owner {
		gen := c.generation
		c.mu.Unlock()
		return false, false, gen, "active_elsewhere"
	}
	needDBCheck := c.hintDirty || (c.clock().UnixMilli()+playbackLeaseVerifyMarginMs >= c.expiresAtMs)
	gen := c.generation
	c.mu.Unlock()

	if !needDBCheck {
		return true, false, gen, ""
	}
	return c.VerifyForSynthesis(ctx)
}

// MarkHintReceived flags that a cross-Hub lease_changed hint with a newer
// generation arrived so the connection verifies and preempts promptly.
func (c *playbackLeaseController) MarkHintReceived(hintGen int64) bool {
	if !c.Enabled() {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.owner && (hintGen <= 0 || hintGen > c.generation) {
		c.hintDirty = true
		return true
	}
	return false
}

// StartReplyAttempt atomically verifies the playback lease and records a
// "started" voice_playback_attempts row before releasing reply audio frames.
func (c *playbackLeaseController) StartReplyAttempt(ctx context.Context, replyID, messageID, playbackID string, playbackGen uint64) (ok bool, lostNow bool, generation int64, reason string) {
	if !c.Enabled() || replyID == "" {
		return true, false, 0, ""
	}
	c.mu.Lock()
	if !c.owner {
		gen := c.generation
		c.mu.Unlock()
		return false, false, gen, "active_elsewhere"
	}
	gen := c.generation
	c.mu.Unlock()

	att, err := c.store.StartPlaybackAttempt(ctx, store.StartPlaybackAttemptInput{
		OwnerUserID:     c.userID,
		ItemKind:        store.VoicePlaybackItemReply,
		ItemID:          replyID,
		ReplyID:         replyID,
		MessageID:       messageID,
		DeviceID:        c.deviceID,
		LeaseGeneration: gen,
	})
	if err == nil {
		c.mu.Lock()
		c.activeAttemptID = att.ID
		c.activeAttemptMsgID = messageID
		c.activeAttemptPlaybackID = playbackID
		c.activeAttemptGeneration = playbackGen
		c.mu.Unlock()
		return true, false, gen, ""
	}

	reason = "storage_unavailable"
	latestGen := gen
	if errors.Is(err, store.ErrVoicePlaybackLeaseLost) {
		reason = "expired"
		if st, stErr := c.store.GetPlaybackLeaseStatus(ctx, c.userID, c.deviceID); stErr == nil {
			if st.Generation > latestGen {
				latestGen = st.Generation
			}
			if st.ActiveElsewhere || st.Generation > gen {
				reason = "taken_over"
			}
		}
	} else {
		c.logger.Warn("voice start playback attempt failed",
			"user_id", c.userID,
			"reply_id", replyID,
			"error", err,
		)
	}
	c.mu.Lock()
	if c.generation == gen {
		c.owner = false
		c.expiresAtMs = 0
		c.generation = latestGen
		c.hintDirty = false
		if !errors.Is(err, store.ErrVoicePlaybackLeaseLost) {
			c.degraded = true
		}
	}
	c.mu.Unlock()
	return false, true, latestGen, reason
}

// FinishActiveAttempt transitions the currently tracked playback attempt to
// completed or interrupted. When messageID is non-empty, only finishes if it
// matches the tracked attempt.
func (c *playbackLeaseController) FinishActiveAttempt(ctx context.Context, messageID string, state store.VoicePlaybackAttemptState) {
	if !c.Enabled() {
		return
	}
	c.mu.Lock()
	attID := c.activeAttemptID
	attMsgID := c.activeAttemptMsgID
	if attID == "" || (messageID != "" && attMsgID != "" && attMsgID != messageID) {
		c.mu.Unlock()
		return
	}
	c.activeAttemptID = ""
	c.activeAttemptMsgID = ""
	c.activeAttemptPlaybackID = ""
	c.activeAttemptGeneration = 0
	c.mu.Unlock()

	if _, err := c.store.FinishPlaybackAttempt(ctx, c.userID, attID, state); err != nil {
		c.logger.Warn("voice finish playback attempt failed",
			"user_id", c.userID,
			"attempt_id", attID,
			"state", string(state),
			"error", err,
		)
	}
}

// FinishAttemptForPlayback transitions the tracked playback attempt only when
// its (playbackID, playbackGen) exactly matches the settled playback stream.
// Empty playbackID or zero playbackGen never acts as a wildcard.
func (c *playbackLeaseController) FinishAttemptForPlayback(ctx context.Context, playbackID string, playbackGen uint64, state store.VoicePlaybackAttemptState) {
	if !c.Enabled() || playbackID == "" || playbackGen == 0 {
		return
	}
	c.mu.Lock()
	attID := c.activeAttemptID
	if attID == "" || c.activeAttemptPlaybackID != playbackID || c.activeAttemptGeneration != playbackGen {
		c.mu.Unlock()
		return
	}
	c.activeAttemptID = ""
	c.activeAttemptMsgID = ""
	c.activeAttemptPlaybackID = ""
	c.activeAttemptGeneration = 0
	c.mu.Unlock()

	if _, err := c.store.FinishPlaybackAttempt(ctx, c.userID, attID, state); err != nil {
		c.logger.Warn("voice finish playback attempt failed",
			"user_id", c.userID,
			"attempt_id", attID,
			"state", string(state),
			"error", err,
		)
	}
}
