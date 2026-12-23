package telegram

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewPluginLogger_HclogJSON(t *testing.T) {
	var buf bytes.Buffer
	log := NewPluginLogger(&buf, slog.LevelDebug)
	log.Warn("Failed to send", "chat_id", 42, "error", errors.New("boom"))

	var line map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &line))
	assert.Equal(t, "warn", line["@level"])
	assert.Equal(t, "Failed to send", line["@message"])
	assert.Equal(t, "boom", line["error"])
	assert.EqualValues(t, 42, line["chat_id"])
	_, err := time.Parse(hclogTimeFormat, line["@timestamp"].(string))
	assert.NoError(t, err, "go-plugin drops to DEBUG when @timestamp does not parse")
	for _, k := range []string{"level", "msg", "time"} {
		assert.NotContains(t, line, k)
	}
}

// The handler passes the caller's attributes through ReplaceAttr too: a
// "time" attribute that is not a time.Time must not panic, and a "level"
// attribute that is not a slog.Level keeps its value.
func TestNewPluginLogger_CallerTimeAndLevelAttrs(t *testing.T) {
	var buf bytes.Buffer
	log := NewPluginLogger(&buf, slog.LevelDebug)
	require.NotPanics(t, func() {
		log.Info("retry", "time", "not-a-time", "level", 3)
	})

	var line map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &line))
	assert.Equal(t, "info", line["@level"])
	assert.Equal(t, "not-a-time", line["time"])
	assert.EqualValues(t, 3, line["level"])
	_, err := time.Parse(hclogTimeFormat, line["@timestamp"].(string))
	assert.NoError(t, err)
}
