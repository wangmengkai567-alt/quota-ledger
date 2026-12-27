package proxy

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"unicode/utf8"
)

func splitSSE(data []byte, atEOF bool) (advance int, token []byte, err error) {
	lineStart := 0
	for i := 0; i < len(data); {
		switch data[i] {
		case '\n':
			if i == lineStart {
				return i + 1, data[:lineStart], nil
			}
			i++
			lineStart = i
		case '\r':
			width := 1
			if i+1 < len(data) && data[i+1] == '\n' {
				width = 2
			} else if i+1 == len(data) && !atEOF {
				return 0, nil, nil
			}
			if i == lineStart {
				return i + width, data[:lineStart], nil
			}
			i += width
			lineStart = i
		default:
			i++
		}
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

func eventData(event []byte) (string, error) {
	event = bytes.TrimRight(event, "\r\n")
	lines := strings.FieldsFunc(string(event), func(r rune) bool { return r == '\n' || r == '\r' })
	var data strings.Builder
	dataFields := 0
	for _, line := range lines {
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		name, value, found := strings.Cut(line, ":")
		if !found {
			name, value = line, ""
		}
		if name != "data" {
			continue
		}
		value = strings.TrimPrefix(value, " ")
		if dataFields > 0 {
			data.WriteByte('\n')
		}
		data.WriteString(value)
		dataFields++
	}
	return data.String(), nil
}

func validateEvent(event []byte) error {
	if len(bytes.TrimSpace(event)) == 0 {
		return errors.New("empty SSE event")
	}
	if !utf8.Valid(event) {
		return errors.New("SSE event is not valid UTF-8")
	}
	return nil
}

func normalizeEvent(event []byte) ([]byte, error) {
	if err := validateEvent(event); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, err
		}
		return nil, err
	}
	event = bytes.TrimRight(event, "\r\n")
	result := make([]byte, 0, len(event)+2)
	result = append(result, event...)
	result = append(result, '\n', '\n')
	return result, nil
}
