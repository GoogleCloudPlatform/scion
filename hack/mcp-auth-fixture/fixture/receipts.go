package fixture

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Receipt is a sanitized executor-only evidence record for MCP requests.
// It intentionally contains no headers, tokens, token hashes, authorization
// codes, query URLs, or credentials.
type Receipt struct {
	RunID     string `json:"run_id"`
	Subject   string `json:"subject"`
	Method    string `json:"method"`
	Challenge string `json:"challenge"`
	Outcome   string `json:"outcome"`
	Timestamp string `json:"timestamp"`
}

type receiptSink struct {
	mu       sync.Mutex
	filePath string
	items    []Receipt
}

func newReceiptSink(filePath string) (*receiptSink, error) {
	if filePath != "" {
		if err := os.MkdirAll(filepath.Dir(filePath), 0o700); err != nil {
			return nil, fmt.Errorf("create receipts dir: %w", err)
		}
	}
	return &receiptSink{filePath: filePath}, nil
}

func (r *receiptSink) emit(rec Receipt, now time.Time) {
	rec.Timestamp = now.UTC().Format(time.RFC3339Nano)
	// Enforce bounded non-secret challenge field length in receipts.
	if len(rec.Challenge) > MaxChallengeLen {
		rec.Challenge = ""
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.items = append(r.items, rec)

	if r.filePath == "" {
		return
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return
	}
	line = append(line, '\n')
	f, err := os.OpenFile(r.filePath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(line)
	_ = f.Close()
}

func (r *receiptSink) snapshot() []Receipt {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Receipt, len(r.items))
	copy(out, r.items)
	return out
}
