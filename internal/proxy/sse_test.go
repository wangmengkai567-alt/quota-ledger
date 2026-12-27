package proxy

import (
	"bufio"
	"bytes"
	"reflect"
	"testing"
	"testing/iotest"
)

func TestSplitSSEAcrossSingleByteReads(t *testing.T) {
	t.Parallel()

	input := "data: {\"delta\":{\"content\":\"你好🌍\"}}\r\n" +
		"data: {\"usage\":null}\r\n\r\n" +
		": comment\n\n" +
		"data: [DONE]\n\n"
	scanner := bufio.NewScanner(iotest.OneByteReader(bytes.NewBufferString(input)))
	scanner.Split(splitSSE)
	var events []string
	for scanner.Scan() {
		raw := bytes.Clone(scanner.Bytes())
		normalized, err := normalizeEvent(raw)
		if err != nil {
			t.Fatalf("normalizeEvent() error: %v", err)
		}
		events = append(events, string(normalized))
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scanner error: %v", err)
	}
	want := []string{
		"data: {\"delta\":{\"content\":\"你好🌍\"}}\r\ndata: {\"usage\":null}\n\n",
		": comment\n\n",
		"data: [DONE]\n\n",
	}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events = %#v, want %#v", events, want)
	}
}

func TestSplitSSEAtEOF(t *testing.T) {
	t.Parallel()

	scanner := bufio.NewScanner(bytes.NewBufferString("data: final"))
	scanner.Split(splitSSE)
	if !scanner.Scan() {
		t.Fatalf("Scan() = false, error = %v", scanner.Err())
	}
	if got := scanner.Text(); got != "data: final" {
		t.Fatalf("token = %q", got)
	}
	if scanner.Scan() || scanner.Err() != nil {
		t.Fatalf("unexpected trailing token or error: %v", scanner.Err())
	}
}

func TestEventData(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		event string
		want  string
	}{
		{name: "comments and fields", event: ": comment\nevent: message\ndata: one\ndata: two", want: "one\ntwo"},
		{name: "no space", event: "data:value", want: "value"},
		{name: "field without colon", event: "data", want: ""},
		{name: "leading empty line", event: "data:\ndata: value", want: "\nvalue"},
		{name: "interleaved empty line", event: "data: one\ndata:\ndata: three", want: "one\n\nthree"},
		{name: "done", event: "data: [DONE]", want: "[DONE]"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, err := eventData([]byte(test.event))
			if err != nil {
				t.Fatalf("eventData() error: %v", err)
			}
			if got != test.want {
				t.Fatalf("eventData() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestNormalizeEventValidation(t *testing.T) {
	t.Parallel()

	for _, event := range [][]byte{nil, []byte(" \r\n"), {0xff}} {
		if _, err := normalizeEvent(event); err == nil {
			t.Fatalf("normalizeEvent(%v) error = nil", event)
		}
	}
	event, err := normalizeEvent([]byte("data: ok\r\n"))
	if err != nil {
		t.Fatalf("normalizeEvent() error: %v", err)
	}
	if !bytes.Equal(event, []byte("data: ok\n\n")) {
		t.Fatalf("normalizeEvent() = %q", event)
	}
}
