package handler

import (
	"errors"
	"io"
	"net/http"
	"strconv"
)

// maxPreallocBody caps trust in Content-Length for buffer pre-sizing so a client cannot
// force a huge up-front allocation; larger bodies grow incrementally.
const maxPreallocBody = 8 << 20

// readRequestBody reads the body to EOF, pre-sizing from a plausible Content-Length to
// avoid repeated growth copies on large JSON; the length is a hint only — chunked or
// wrong values must never truncate or over-read.
func readRequestBody(r *http.Request) ([]byte, error) {
	if r == nil || r.Body == nil {
		return nil, nil
	}
	if n, err := strconv.ParseInt(r.Header.Get("Content-Length"), 10, 64); err == nil && n > 0 && n <= maxPreallocBody {
		buf := make([]byte, 0, n)
		for {
			if len(buf) == cap(buf) {
				// The declared length was short; let append grow from here.
				rest, readErr := io.ReadAll(r.Body)
				buf = append(buf, rest...)
				if readErr != nil {
					return buf, readErr
				}
				return buf, nil
			}
			read, readErr := r.Body.Read(buf[len(buf):cap(buf)])
			buf = buf[:len(buf)+read]
			if readErr != nil {
				if errors.Is(readErr, io.EOF) {
					return buf, nil
				}
				return buf, readErr
			}
		}
	}
	return io.ReadAll(r.Body)
}
