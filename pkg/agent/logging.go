package agent

import (
	"encoding/json"
	"io"
	"os"
	"time"
)

// LogWriter is the sink for structured logs. It defaults to stdout; tests swap
// it to capture and assert on emitted log events (see captureLogs in the tests).
var LogWriter io.Writer = os.Stdout

func LogJSON(level, msg string, fields map[string]interface{}) {
	entry := map[string]interface{}{
		"ts":    time.Now().UTC().Format(time.RFC3339),
		"level": level,
		"msg":   msg,
	}
	for k, v := range fields {
		entry[k] = v
	}
	b, err := json.Marshal(entry)
	if err != nil {
		return
	}
	b = append(b, '\n')
	_, _ = LogWriter.Write(b)
}
