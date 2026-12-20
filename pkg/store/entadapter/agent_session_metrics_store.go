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

package entadapter

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	entasm "github.com/GoogleCloudPlatform/scion/pkg/ent/agentsessionmetrics"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/predicate"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// AgentSessionMetricsStore implements store.AgentSessionMetricsStore using the
// Ent ORM.
type AgentSessionMetricsStore struct {
	client *ent.Client
}

// NewAgentSessionMetricsStore creates a new Ent-backed AgentSessionMetricsStore.
func NewAgentSessionMetricsStore(client *ent.Client) *AgentSessionMetricsStore {
	return &AgentSessionMetricsStore{client: client}
}

// ============================================================================
// Conversion helpers
// ============================================================================

func entAgentSessionMetricsToStore(e *ent.AgentSessionMetrics) *store.AgentSessionMetrics {
	return &store.AgentSessionMetrics{
		ID:              e.ID.String(),
		AgentID:         e.AgentID,
		ProjectID:       e.ProjectID,
		SessionID:       e.SessionID,
		StartedAt:       e.StartedAt,
		EndedAt:         e.EndedAt,
		Status:          e.Status,
		TurnCount:       e.TurnCount,
		Model:           e.Model,
		TokensInput:     e.TokensInput,
		TokensOutput:    e.TokensOutput,
		TokensCached:    e.TokensCached,
		TokensReasoning: e.TokensReasoning,
		ToolCalls:       e.ToolCalls,
		Languages:       e.Languages,
		CreatedAt:       e.CreatedAt,
		ConvertedAt:     e.ConvertedAt,
	}
}

// ============================================================================
// CRUD operations
// ============================================================================

// CreateAgentSessionMetrics persists a new session metrics record. A record
// for the same agent, session ID and start time (one segment of a session)
// is never replaced: the unique index on (agent_id, session_id, started_at)
// rejects the insert, m is filled with the stored record's ID and creation
// time, and store.ErrAlreadyExists is returned. A resumed session's later
// segment has its own start time and is stored as its own record.
func (s *AgentSessionMetricsStore) CreateAgentSessionMetrics(ctx context.Context, m *store.AgentSessionMetrics) error {
	if m.AgentID == "" || m.ProjectID == "" || m.SessionID == "" {
		return store.ErrInvalidInput
	}

	builder := s.client.AgentSessionMetrics.Create().
		SetAgentID(m.AgentID).
		SetProjectID(m.ProjectID).
		SetSessionID(m.SessionID).
		SetStartedAt(m.StartedAt).
		SetNillableEndedAt(m.EndedAt).
		SetTurnCount(m.TurnCount).
		SetTokensInput(m.TokensInput).
		SetTokensOutput(m.TokensOutput).
		SetTokensCached(m.TokensCached).
		SetTokensReasoning(m.TokensReasoning).
		SetNillableConvertedAt(m.ConvertedAt)

	if m.ID != "" {
		uid, err := uuid.Parse(m.ID)
		if err != nil {
			return store.ErrInvalidInput
		}
		builder = builder.SetID(uid)
	}
	if m.Status != "" {
		builder = builder.SetStatus(m.Status)
	}
	if m.Model != "" {
		builder = builder.SetModel(m.Model)
	}
	if len(m.ToolCalls) > 0 {
		builder = builder.SetToolCalls(m.ToolCalls)
	}
	if len(m.Languages) > 0 {
		builder = builder.SetLanguages(m.Languages)
	}

	created, err := builder.Save(ctx)
	if err != nil {
		if ent.IsConstraintError(err) {
			if existing, qerr := s.client.AgentSessionMetrics.Query().
				Where(entasm.AgentIDEQ(m.AgentID), entasm.SessionIDEQ(m.SessionID), entasm.StartedAtEQ(m.StartedAt)).
				Only(ctx); qerr == nil {
				m.ID = existing.ID.String()
				m.CreatedAt = existing.CreatedAt
				return store.ErrAlreadyExists
			}
		}
		return mapError(err)
	}

	// Write back the generated ID and timestamp.
	m.ID = created.ID.String()
	m.CreatedAt = created.CreatedAt
	return nil
}

// GetAgentSessionMetrics retrieves a session metrics record by ID.
func (s *AgentSessionMetricsStore) GetAgentSessionMetrics(ctx context.Context, id string) (*store.AgentSessionMetrics, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return nil, err
	}

	e, err := s.client.AgentSessionMetrics.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entAgentSessionMetricsToStore(e), nil
}

// defaultMetricsListLimit caps unbounded list queries to prevent runaway
// responses for long-lived agents. Pagination via ListOptions can be added
// in a future milestone.
const defaultMetricsListLimit = 100

// ListAgentSessionMetricsByAgent returns session metrics for an agent,
// ordered by started_at descending, capped at defaultMetricsListLimit.
func (s *AgentSessionMetricsStore) ListAgentSessionMetricsByAgent(ctx context.Context, agentID string) ([]*store.AgentSessionMetrics, error) {
	return s.listAgentSessionMetrics(ctx, entasm.AgentIDEQ(agentID))
}

// ListAgentSessionMetricsByProject returns session metrics for all agents
// in a project, ordered by started_at descending, capped at defaultMetricsListLimit.
func (s *AgentSessionMetricsStore) ListAgentSessionMetricsByProject(ctx context.Context, projectID string) ([]*store.AgentSessionMetrics, error) {
	return s.listAgentSessionMetrics(ctx, entasm.ProjectIDEQ(projectID))
}

func (s *AgentSessionMetricsStore) listAgentSessionMetrics(ctx context.Context, filter predicate.AgentSessionMetrics) ([]*store.AgentSessionMetrics, error) {
	entities, err := s.client.AgentSessionMetrics.
		Query().
		Where(filter).
		Order(ent.Desc(entasm.FieldStartedAt)).
		Limit(defaultMetricsListLimit).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	result := make([]*store.AgentSessionMetrics, 0, len(entities))
	for _, e := range entities {
		result = append(result, entAgentSessionMetricsToStore(e))
	}
	return result, nil
}

// ============================================================================
// Aggregation queries (SQL-level COUNT/SUM)
// ============================================================================

type agentSessionMetricsAggregateRow struct {
	Count           int    `json:"count"`
	SumTokensInput  *int64 `json:"sum_tokens_input"`
	SumTokensOutput *int64 `json:"sum_tokens_output"`
	SumTokensCached *int64 `json:"sum_tokens_cached"`
	SumTokensReason *int64 `json:"sum_tokens_reasoning"`
	SumTurnCount    *int64 `json:"sum_turn_count"`
}

// AggregateByAgent returns SQL-level aggregate totals for an agent's sessions.
func (s *AgentSessionMetricsStore) AggregateByAgent(ctx context.Context, agentID string) (*store.AgentSessionMetricsAggregates, error) {
	return s.aggregateAgentSessionMetrics(ctx, entasm.AgentIDEQ(agentID))
}

// AggregateByProject returns SQL-level aggregate totals for a project's sessions.
func (s *AgentSessionMetricsStore) AggregateByProject(ctx context.Context, projectID string) (*store.AgentSessionMetricsAggregates, error) {
	return s.aggregateAgentSessionMetrics(ctx, entasm.ProjectIDEQ(projectID))
}

func (s *AgentSessionMetricsStore) aggregateAgentSessionMetrics(ctx context.Context, filter predicate.AgentSessionMetrics) (*store.AgentSessionMetricsAggregates, error) {
	var rows []agentSessionMetricsAggregateRow
	err := s.client.AgentSessionMetrics.
		Query().
		Where(filter).
		Aggregate(
			ent.As(ent.Count(), "count"),
			ent.As(ent.Sum(entasm.FieldTokensInput), "sum_tokens_input"),
			ent.As(ent.Sum(entasm.FieldTokensOutput), "sum_tokens_output"),
			ent.As(ent.Sum(entasm.FieldTokensCached), "sum_tokens_cached"),
			ent.As(ent.Sum(entasm.FieldTokensReasoning), "sum_tokens_reasoning"),
			ent.As(ent.Sum(entasm.FieldTurnCount), "sum_turn_count"),
		).
		Scan(ctx, &rows)
	if err != nil {
		return nil, mapError(err)
	}

	if len(rows) == 0 {
		return &store.AgentSessionMetricsAggregates{}, nil
	}

	value := func(p *int64) int64 {
		if p == nil {
			return 0
		}
		return *p
	}
	return &store.AgentSessionMetricsAggregates{
		Count:           rows[0].Count,
		SumTokensInput:  value(rows[0].SumTokensInput),
		SumTokensOutput: value(rows[0].SumTokensOutput),
		SumTokensCached: value(rows[0].SumTokensCached),
		SumTokensReason: value(rows[0].SumTokensReason),
		SumTurnCount:    value(rows[0].SumTurnCount),
	}, nil
}

// CountDistinctAgentsByProject returns the number of distinct agents that have
// at least one session metrics record in the given project.
func (s *AgentSessionMetricsStore) CountDistinctAgentsByProject(ctx context.Context, projectID string) (int, error) {
	var groups []struct {
		AgentID string `json:"agent_id"`
	}

	err := s.client.AgentSessionMetrics.
		Query().
		Where(entasm.ProjectIDEQ(projectID)).
		GroupBy(entasm.FieldAgentID).
		Scan(ctx, &groups)
	if err != nil {
		return 0, mapError(err)
	}
	return len(groups), nil
}

// CountSessionMetrics implements store.AgentSessionMetricsStore.CountSessionMetrics.
// Computes exact COUNT(DISTINCT (agent_id, session_id)) over [Since, Until]
// without summing per-bucket counts, and when IncludeEvents is true returns
// distinct (agent_id, session_id, started_at) tuples for timezone-aware daily
// deduplication. Works identically on SQLite and Postgres.
func (s *AgentSessionMetricsStore) CountSessionMetrics(ctx context.Context, q store.SessionMetricsCountQuery) (*store.SessionMetricsCountResult, error) {
	drv := s.client.Driver()
	dialectName := drv.Dialect()

	var whereParts []string
	var whereArgs []any
	if q.ProjectID != "" {
		whereParts = append(whereParts, entasm.FieldProjectID+" = ?")
		whereArgs = append(whereArgs, q.ProjectID)
	}
	if !q.Since.IsZero() {
		whereParts = append(whereParts, entasm.FieldStartedAt+" >= ?")
		whereArgs = append(whereArgs, q.Since.UTC())
	}
	if !q.Until.IsZero() {
		whereParts = append(whereParts, entasm.FieldStartedAt+" <= ?")
		whereArgs = append(whereArgs, q.Until.UTC())
	}
	whereSQL := ""
	if len(whereParts) > 0 {
		whereSQL = " WHERE " + strings.Join(whereParts, " AND ")
	}

	totalSQL := fmt.Sprintf(
		"SELECT COUNT(*) FROM (SELECT DISTINCT %s, %s FROM %s%s) AS distinct_sessions",
		entasm.FieldAgentID,
		entasm.FieldSessionID,
		entasm.Table,
		whereSQL,
	)
	totalRows := &entsql.Rows{}
	if err := drv.Query(ctx, usageRebindSQL(dialectName, totalSQL), whereArgs, totalRows); err != nil {
		return nil, mapError(err)
	}
	var total int64
	if totalRows.Next() {
		if err := totalRows.Scan(&total); err != nil {
			_ = totalRows.Close()
			return nil, mapError(err)
		}
	}
	if err := totalRows.Err(); err != nil {
		_ = totalRows.Close()
		return nil, mapError(err)
	}
	_ = totalRows.Close()

	res := &store.SessionMetricsCountResult{
		TotalSessions: total,
	}
	if !q.IncludeEvents {
		return res, nil
	}

	limit := q.Limit
	if limit <= 0 || limit > maxUsageRollupQueryLimit {
		limit = maxUsageRollupQueryLimit
	}

	// Order newest-first so LIMIT keeps the most recent session segments on
	// truncation; re-sorted ascending below.
	evSQL := fmt.Sprintf(
		"SELECT DISTINCT %s, %s, %s FROM %s%s ORDER BY %s DESC LIMIT ?",
		entasm.FieldAgentID,
		entasm.FieldSessionID,
		entasm.FieldStartedAt,
		entasm.Table,
		whereSQL,
		entasm.FieldStartedAt,
	)
	evArgs := append(append([]any(nil), whereArgs...), limit+1)
	evRows := &entsql.Rows{}
	if err := drv.Query(ctx, usageRebindSQL(dialectName, evSQL), evArgs, evRows); err != nil {
		return nil, mapError(err)
	}
	defer func() { _ = evRows.Close() }()

	for evRows.Next() {
		var agentID, sessionID string
		var rawTime any
		if err := evRows.Scan(&agentID, &sessionID, &rawTime); err != nil {
			return nil, mapError(err)
		}
		ts, err := parseSQLTimestamp(rawTime)
		if err != nil {
			return nil, fmt.Errorf("parse session started_at: %w", err)
		}
		if ts != nil {
			if len(res.Sessions) == limit {
				res.Truncated = true
				break
			}
			res.Sessions = append(res.Sessions, store.SessionStartRef{
				AgentID:   agentID,
				SessionID: sessionID,
				StartedAt: *ts,
			})
		}
	}
	if err := evRows.Err(); err != nil {
		return nil, mapError(err)
	}
	sort.SliceStable(res.Sessions, func(i, j int) bool {
		return res.Sessions[i].StartedAt.Before(res.Sessions[j].StartedAt)
	})
	return res, nil
}

// PurgeConvertedAgentSessionMetrics deletes up to batchSize rows from
// agent_session_metrics where converted_at IS NOT NULL and
// started_at < cutoff, oldest first. Unconverted rows (converted_at IS NULL)
// are never deleted so legacy usage backfill is never skipped.
func (s *AgentSessionMetricsStore) PurgeConvertedAgentSessionMetrics(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	const query = `
DELETE FROM agent_session_metrics
WHERE id IN (
	SELECT id FROM agent_session_metrics
	WHERE converted_at IS NOT NULL
	  AND started_at < ?
	ORDER BY started_at ASC
	LIMIT ?
)`
	return execRetentionDeleteBatch(ctx, s.client, query, []any{cutoff.UTC(), batchSize}, batchSize)
}
