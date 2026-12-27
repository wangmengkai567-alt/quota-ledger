package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strings"

	"tally/internal/ledger"
)

func parseUsage(raw json.RawMessage) (ledger.Usage, bool, bool) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return ledger.Usage{}, false, false
	}
	var fields struct {
		Input  json.RawMessage `json:"prompt_tokens"`
		Output json.RawMessage `json:"completion_tokens"`
		Total  json.RawMessage `json:"total_tokens"`
	}
	if json.Unmarshal(raw, &fields) != nil {
		return ledger.Usage{}, true, false
	}
	input, inputOK := usageInteger(fields.Input)
	output, outputOK := usageInteger(fields.Output)
	total, totalOK := usageInteger(fields.Total)
	if !inputOK || !outputOK || !totalOK || input > math.MaxInt64-output || total != input+output {
		return ledger.Usage{}, true, false
	}
	return ledger.Usage{InputTokens: input, OutputTokens: output, TotalTokens: total}, true, true
}

func usageInteger(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var decoded any
	if decoder.Decode(&decoded) != nil {
		return 0, false
	}
	number, ok := decoded.(json.Number)
	if !ok {
		return 0, false
	}
	value, err := number.Int64()
	return value, err == nil && value >= 0
}

func withoutUsage(event []byte) ([]byte, error) {
	data, err := eventData(event)
	if err != nil || data == "" {
		return nil, errors.New("usage event has no JSON data")
	}
	decoder := json.NewDecoder(strings.NewReader(data))
	decoder.UseNumber()
	var fields map[string]any
	if err := decoder.Decode(&fields); err != nil || fields == nil {
		return nil, errors.New("usage event is not a JSON object")
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, errors.New("usage event has trailing JSON")
	}
	delete(fields, "usage")
	payload, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimRight(string(event), "\r\n"), "\n")
	result := make([]string, 0, len(lines))
	replaced := false
	for _, line := range lines {
		plain := strings.TrimSuffix(line, "\r")
		name, _, _ := strings.Cut(plain, ":")
		if name != "data" {
			result = append(result, line)
			continue
		}
		if !replaced {
			result = append(result, "data: "+string(payload))
			replaced = true
		}
	}
	if !replaced {
		return nil, errors.New("usage event has no data field")
	}
	return []byte(strings.Join(result, "\n")), nil
}
