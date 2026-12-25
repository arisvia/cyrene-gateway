package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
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

// rejectDuplicateJSONKeys scans a JSON payload iteratively and returns an error if any
// JSON object (top-level or nested) contains duplicate keys. Prevents model-mapping and
// billing smuggling where different parsers pick the first vs. last occurrence of a key.
func rejectDuplicateJSONKeys(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	type frame struct {
		isObject  bool
		expectKey bool
		seen      map[string]struct{}
	}
	var stack []frame

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}

		if d, ok := tok.(json.Delim); ok {
			switch d {
			case '{':
				if n := len(stack); n > 0 && stack[n-1].isObject {
					stack[n-1].expectKey = true
				}
				stack = append(stack, frame{isObject: true, expectKey: true, seen: make(map[string]struct{})})
			case '[':
				if n := len(stack); n > 0 && stack[n-1].isObject {
					stack[n-1].expectKey = true
				}
				stack = append(stack, frame{isObject: false})
			case '}', ']':
				if len(stack) > 0 {
					stack = stack[:len(stack)-1]
				}
			}
			continue
		}

		if n := len(stack); n > 0 && stack[n-1].isObject {
			if stack[n-1].expectKey {
				key, ok := tok.(string)
				if !ok {
					return fmt.Errorf("expected object key")
				}
				if _, dup := stack[n-1].seen[key]; dup {
					return fmt.Errorf("duplicate JSON key %q", key)
				}
				stack[n-1].seen[key] = struct{}{}
				stack[n-1].expectKey = false
			} else {
				stack[n-1].expectKey = true
			}
		}
	}
}

func unmarshalJSONNoDupKeys(raw []byte, dst any) error {
	if err := rejectDuplicateJSONKeys(raw); err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}
