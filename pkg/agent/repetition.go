package agent

import "bytes"

// repetitionDetector flags streaming output that is stuck in a loop by looking
// for the same window of trailing bytes repeating multiple times across an
// assembled rolling buffer. It works on assembled text instead of per-chunk
// equality, so the detection survives the inference server splitting a
// repeated token across arbitrary chunk boundaries.
type repetitionDetector struct {
	buf            []byte
	sinceLastCheck int
}

func newRepetitionDetector() *repetitionDetector {
	return &repetitionDetector{buf: make([]byte, 0, repetitionBufferSize)}
}

func (d *repetitionDetector) observe(content string) bool {
	if content == "" {
		return false
	}
	d.buf = append(d.buf, content...)
	if len(d.buf) > repetitionBufferSize {
		d.buf = d.buf[len(d.buf)-repetitionBufferSize:]
	}
	d.sinceLastCheck += len(content)
	if d.sinceLastCheck < repetitionCheckInterval {
		return false
	}
	d.sinceLastCheck = 0
	if len(d.buf) < repetitionWindowSize {
		return false
	}
	window := d.buf[len(d.buf)-repetitionWindowSize:]
	return bytes.Count(d.buf, window) >= repetitionThreshold
}

// errStreamCanceled is a sentinel returned from streaming-helper closures when
