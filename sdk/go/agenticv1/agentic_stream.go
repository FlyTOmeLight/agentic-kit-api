package agenticv1

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

const maxRunEventFrameBytes = 4 << 20

// RunStreamItem is one SSE frame. ID is the frame's durable cursor, if present.
// Exactly one of Delta and Event is set.
type RunStreamItem struct {
	EventType string
	ID        string
	Delta     *StreamDelta
	Event     *Event
}

// RunEventReader decodes the response body returned by Runs.OpenEvents.
type RunEventReader struct {
	body        io.ReadCloser
	reader      *bufio.Reader
	lastEventID string
	err         error
	firstLine   bool
	skipLF      bool
}

// NewRunEventReader takes ownership of body. Call Close when finished.
func NewRunEventReader(body io.ReadCloser) *RunEventReader {
	r := &RunEventReader{body: body, firstLine: true}
	if body == nil {
		r.err = errors.New("run event stream body is nil")
	} else {
		r.reader = bufio.NewReader(body)
	}
	return r
}

// Next reads one complete frame, allowing up to 4 MiB per frame with line endings
// counted as one byte each. A read or decode error ends iteration. EOF discards a partial frame.
func (r *RunEventReader) Next() (RunStreamItem, error) {
	if r.err != nil {
		return RunStreamItem{}, r.err
	}
	item, err := r.next()
	r.err = err
	return item, err
}

// LastEventID returns the last nonempty ID of a successfully decoded durable event.
// Pass it as LastEventID when reopening the stream.
func (r *RunEventReader) LastEventID() string { return r.lastEventID }

// Close closes the response body.
func (r *RunEventReader) Close() error {
	if r.body == nil {
		return nil
	}
	return r.body.Close()
}

func (r *RunEventReader) next() (RunStreamItem, error) {
	var line []byte
	var data strings.Builder
	var eventType, id string
	remaining := maxRunEventFrameBytes
	for {
		var err error
		line, err = r.readLine(line[:0], remaining)
		if err != nil {
			return RunStreamItem{}, err
		}
		remaining -= len(line) + 1
		value := string(line)
		if r.firstLine {
			value = strings.TrimPrefix(value, "\uFEFF")
			r.firstLine = false
		}
		if value == "" {
			if data.Len() != 0 {
				return r.decode(eventType, id, data.String()[:data.Len()-1])
			}
			remaining = maxRunEventFrameBytes
			eventType, id = "", ""
			continue
		}
		if value[0] == ':' {
			continue
		}
		if !utf8.ValidString(value) {
			value = string([]rune(value))
		}
		field, value, _ := strings.Cut(value, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			eventType = value
		case "id":
			if !strings.ContainsRune(value, 0) {
				id = value
			}
		case "data":
			data.WriteString(value)
			data.WriteByte('\n')
		}
	}
}

func (r *RunEventReader) readLine(line []byte, remaining int) ([]byte, error) {
	for {
		b, err := r.reader.ReadByte()
		if err != nil {
			return nil, err
		}
		if r.skipLF {
			r.skipLF = false
			if b == '\n' {
				continue
			}
		}
		if len(line) == remaining {
			return nil, errors.New("run event stream frame exceeds 4 MiB")
		}
		if b == '\n' || b == '\r' {
			r.skipLF = b == '\r'
			return line, nil
		}
		line = append(line, b)
	}
}

func (r *RunEventReader) decode(eventType, id, data string) (RunStreamItem, error) {
	if eventType == "" {
		eventType = "message"
	}
	item := RunStreamItem{EventType: eventType, ID: id}
	switch eventType {
	case EventModelReasoningDelta, EventModelContentDelta:
		if id != "" {
			return RunStreamItem{}, errors.New("run stream delta has a durable event ID")
		}
		if err := json.Unmarshal([]byte(data), &item.Delta); err != nil {
			return RunStreamItem{}, fmt.Errorf("decode run stream delta: %w", err)
		}
		if item.Delta == nil {
			return RunStreamItem{}, errors.New("run stream delta is null")
		}
	default:
		if err := json.Unmarshal([]byte(data), &item.Event); err != nil {
			return RunStreamItem{}, fmt.Errorf("decode durable run event: %w", err)
		}
		if item.Event == nil {
			return RunStreamItem{}, errors.New("durable run event is null")
		}
		if id != "" {
			r.lastEventID = id
		}
	}
	return item, nil
}
