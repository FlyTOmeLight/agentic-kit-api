package agenticv1

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func TestRunEventReaderDecodesBothStreams(t *testing.T) {
	reader := NewRunEventReader(io.NopCloser(strings.NewReader(
		"\ufeff: heartbeat\r\n\r\n" +
			"event: discarded\nid: skipped\n\n" +
			"event:RunStarted\r\nid: run:1\r\ndata: {\r\ndata:\t\"seq\": 1, \"kind\": \"RunStarted\"}\r\n\r\n" +
			"event: ModelReasoningDelta\ndata: {\"delta\":\"thinking\"}\n\n" +
			"event: ModelContentDelta\nid\ndata: {\"delta\":\"answer\"}\n\n" +
			"event:  Custom\nid:  run:2\nid: ignored\x00id\nretry: invalid\nunknown\ndata: {}\n\n" +
			"event: RunCompleted\nid: run:3\ndata: {}\n",
	)))
	defer reader.Close()

	for _, want := range []struct {
		kind, id, cursor, delta string
	}{
		{kind: "RunStarted", id: "run:1", cursor: "run:1", delta: ""},
		{kind: EventModelReasoningDelta, id: "", cursor: "run:1", delta: "thinking"},
		{kind: EventModelContentDelta, id: "", cursor: "run:1", delta: "answer"},
		{kind: " Custom", id: " run:2", cursor: " run:2", delta: ""},
	} {
		item, err := reader.Next()
		if err != nil || item.EventType != want.kind || item.ID != want.id ||
			reader.LastEventID() != want.cursor {
			t.Fatalf("Next() = %+v, %v, cursor %q; want %+v", item, err, reader.LastEventID(), want)
		}
		if want.delta == "" {
			if item.Event == nil || item.Delta != nil ||
				(want.kind == "RunStarted" && item.Event.Seq != 1) {
				t.Fatalf("expected durable event: %+v", item)
			}
		} else if item.Event != nil || item.Delta == nil || item.Delta.Delta != want.delta {
			t.Fatalf("expected delta %q: %+v", want.delta, item)
		}
	}
	if _, err := reader.Next(); err != io.EOF || reader.LastEventID() != " run:2" {
		t.Fatalf("incomplete frame: cursor=%q err=%v", reader.LastEventID(), err)
	}
}

func TestRunEventReaderFrameLimit(t *testing.T) {
	t.Run("larger than 64 KiB", func(t *testing.T) {
		delta := strings.Repeat("界", 32<<10)
		r := NewRunEventReader(io.NopCloser(strings.NewReader(
			"event:ModelContentDelta\ndata:{\"delta\":\"" + delta + "\"}\n\n",
		)))
		defer r.Close()
		item, err := r.Next()
		if err != nil || item.Delta == nil || item.Delta.Delta != delta {
			t.Fatalf("could not decode large delta: %v", err)
		}
	})
	for _, tc := range []struct{ name, input string }{
		{name: "long line", input: "data:" + strings.Repeat("x", maxRunEventFrameBytes)},
		{name: "many short fields", input: strings.Repeat("data:{\n", maxRunEventFrameBytes/7+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRunEventReader(io.NopCloser(strings.NewReader(tc.input)))
			defer r.Close()
			if _, err := r.Next(); err == nil || !strings.Contains(err.Error(), "exceeds 4 MiB") {
				t.Fatalf("expected size limit error, got %v", err)
			}
		})
	}
}

func TestRunEventReaderRejectsMalformedFrames(t *testing.T) {
	for _, tc := range []struct{ name, frame, message string }{
		{name: "durable JSON", frame: "id:new\ndata:{bad\n\n", message: "decode durable"},
		{name: "delta JSON", frame: "event:ModelContentDelta\ndata:[]\n\n", message: "decode run stream delta"},
		{name: "null", frame: "id:new\ndata:null\n\n", message: "is null"},
		{name: "empty data field", frame: "data\n\n", message: "decode durable"},
		{name: "delta with ID", frame: "event:ModelReasoningDelta\nid:new\ndata:{}\n\n", message: "delta has a durable event ID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRunEventReader(io.NopCloser(strings.NewReader("id:previous\ndata:{}\n\n" + tc.frame)))
			defer r.Close()
			item, err := r.Next()
			if err != nil || item.EventType != "message" || item.ID != "previous" {
				t.Fatalf("first event: %+v, %v", item, err)
			}
			if _, err = r.Next(); err == nil || !strings.Contains(err.Error(), tc.message) ||
				r.LastEventID() != "previous" {
				t.Fatalf("malformed frame: err=%v, cursor=%q", err, r.LastEventID())
			}
		})
	}
}

func TestRunEventReaderEOFAndClose(t *testing.T) {
	for _, input := range []string{"", ": heartbeat\r\n\r\n", "id:new\ndata:{}", "id:new\ndata:{}\n"} {
		r := NewRunEventReader(io.NopCloser(strings.NewReader(input)))
		if _, err := r.Next(); err != io.EOF || r.LastEventID() != "" {
			t.Fatalf("read %q: %v, cursor=%q", input, err, r.LastEventID())
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
	}
	closeErr := errors.New("close failed")
	r := NewRunEventReader(runStreamTestBody{Reader: strings.NewReader("data:{}\r\r"), closeErr: closeErr})
	if item, err := r.Next(); err != nil || item.Event == nil {
		t.Fatalf("CR-terminated frame: %+v, %v", item, err)
	}
	if err := r.Close(); !errors.Is(err, closeErr) {
		t.Fatalf("close error = %v", err)
	}
	r = NewRunEventReader(nil)
	if _, err := r.Next(); err == nil || !strings.Contains(err.Error(), "body is nil") {
		t.Fatalf("nil body error = %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
}

type runStreamTestBody struct {
	io.Reader
	closeErr error
}

func (b runStreamTestBody) Close() error { return b.closeErr }
