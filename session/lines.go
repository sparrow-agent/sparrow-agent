package session

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// The limit excludes the line terminator. Use the same limit for header,
// entry, full rewrite and incremental append, including an unterminated EOF.
const maxLineBytes = 64 << 20

func encodeLine(w io.Writer, v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	if buf.Len()-1 > maxLineBytes {
		return fmt.Errorf("session: JSONL record exceeds %d bytes", maxLineBytes)
	}
	_, err := buf.WriteTo(w)
	return err
}

// readLine distinguishes a missing final newline from a complete record.
// Only the slow path for large lines allocates beyond the reader's buffer.
func readLine(r *bufio.Reader) (line []byte, terminated bool, err error) {
	for {
		part, err := r.ReadSlice('\n')
		if err == nil {
			part = part[:len(part)-1]
		}
		if len(line)+len(part) > maxLineBytes {
			return nil, false, fmt.Errorf("session: JSONL record exceeds %d bytes", maxLineBytes)
		}
		if line == nil && err == nil {
			return part, true, nil
		}
		line = append(line, part...)
		switch err {
		case bufio.ErrBufferFull:
			continue
		case nil:
			return line, true, nil
		case io.EOF:
			if len(line) > 0 {
				return line, false, nil
			}
		}
		return nil, false, err
	}
}

// Only an incomplete object at physical EOF can be a torn append. A full
// malformed line, a bad header and semantically invalid entries remain errors.
func tornObject(raw []byte) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return false
	}
	// Decoder distinguishes incomplete input without comparing error text.
	var value json.RawMessage
	return errors.Is(json.NewDecoder(bytes.NewReader(raw)).Decode(&value), io.ErrUnexpectedEOF)
}
