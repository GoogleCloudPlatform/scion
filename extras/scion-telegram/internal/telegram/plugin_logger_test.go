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
