package judge

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	judgev1 "github.com/runcodes-icmc/runcodes/proto/judge/v1"
)

// decodeFrame renders an event and decodes it as the browser does.
func decodeFrame(t *testing.T, event *judgev1.Event) map[string]any {
	t.Helper()

	frame, err := formatEventJSON(event)
	if err != nil {
		t.Fatalf("formatEventJSON: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(frame, &decoded); err != nil {
		t.Fatalf("invalid JSON frame %s: %v", frame, err)
	}

	return decoded
}

func TestFormatStatusFrame(t *testing.T) {
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	frame := decodeFrame(t, &judgev1.Event{
		Type: "status", CommitId: 3, Seq: 2,
		Payload: &judgev1.Event_Status{Status: &judgev1.StatusEvent{
			Status: "compiling", At: timestamppb.New(at),
		}},
	})

	if frame["type"] != "status" || frame["commit_id"] != float64(3) || frame["seq"] != float64(2) {
		t.Fatalf("unexpected envelope: %v", frame)
	}
	if frame["status"] != "compiling" {
		t.Fatalf("status = %v", frame["status"])
	}
	if frame["at"] != at.Format(time.RFC3339Nano) {
		t.Fatalf("at = %v, want %s", frame["at"], at.Format(time.RFC3339Nano))
	}
}

func TestFormatCompilationFrame(t *testing.T) {
	frame := decodeFrame(t, &judgev1.Event{
		Type: "compilation", CommitId: 3, Seq: 1,
		Payload: &judgev1.Event_Compilation{Compilation: &judgev1.CompilationEvent{
			Compiled: true, Message: "ok", Error: "", At: timestamppb.New(time.Now()),
		}},
	})

	if frame["compiled"] != true || frame["message"] != "ok" {
		t.Fatalf("unexpected compilation frame: %v", frame)
	}
	if _, ok := frame["error"]; !ok {
		t.Fatal("compilation frames must always carry an error field")
	}
}

func TestFormatCaseResultFrame(t *testing.T) {
	frame := decodeFrame(t, &judgev1.Event{
		Type: "case_result", CommitId: 8, Seq: 4,
		Payload: &judgev1.Event_CaseResult{CaseResult: &judgev1.CaseResultEvent{
			TestCaseId:     7,
			CpuTime:        0.25,
			WallTime:       0.5,
			MemUsage:       1024,
			Status:         "correct",
			StatusMessage:  "ok",
			UserOutput:     "hello",
			UserOutputType: "text",
		}},
	})

	for key, want := range map[string]any{
		"test_case_id":     float64(7),
		"cpu_time":         0.25,
		"wall_time":        0.5,
		"mem_usage":        float64(1024),
		"status":           "correct",
		"status_message":   "ok",
		"user_output":      "hello",
		"user_output_type": "text",
	} {
		if frame[key] != want {
			t.Errorf("%s = %v, want %v", key, frame[key], want)
		}
	}
	// The frontend requires these to be present even when empty.
	if _, ok := frame["error_message"]; !ok {
		t.Error("case_result frames must always carry error_message")
	}
	if _, ok := frame["reason"]; ok {
		t.Error("an empty reason must be omitted, matching the judge payload")
	}
}

func TestFormatFinishedFrameKeepsZeroValues(t *testing.T) {
	frame := decodeFrame(t, &judgev1.Event{
		Type: "finished", CommitId: 1, Seq: 9,
		Payload: &judgev1.Event_Finished{Finished: &judgev1.FinishedEvent{
			Status:     "completed",
			Score:      0,
			StartedAt:  timestamppb.New(time.Now()),
			FinishedAt: timestamppb.New(time.Now()),
		}},
	})

	// The browser drops a finished event without these two numbers, so zero
	// values must survive the JSON round trip instead of being omitted.
	if _, ok := frame["num_correct_cases"]; !ok {
		t.Fatal("finished frames must carry num_correct_cases even when zero")
	}
	if _, ok := frame["score"]; !ok {
		t.Fatal("finished frames must carry score even when zero")
	}

	var event Event
	raw, err := formatEventJSON(&judgev1.Event{
		Type: "finished", CommitId: 1, Seq: 9,
		Payload: &judgev1.Event_Finished{Finished: &judgev1.FinishedEvent{Status: "completed"}},
	})
	if err != nil {
		t.Fatalf("formatEventJSON: %v", err)
	}
	if err := json.Unmarshal(raw, &event); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if event.NumCorrectCases == nil || *event.NumCorrectCases != 0 {
		t.Fatalf("num_correct_cases = %v, want a pointer to 0", event.NumCorrectCases)
	}
	if event.Score != "0" {
		t.Fatalf("score = %q, want 0", event.Score)
	}
}

func TestFormatTimingsFrame(t *testing.T) {
	detail, err := structpb.NewStruct(map[string]any{
		"image":  "runner-c:latest",
		"pulled": true,
	})
	if err != nil {
		t.Fatalf("NewStruct: %v", err)
	}
	cpu := int64(900)

	frame := decodeFrame(t, &judgev1.Event{
		Type: "timings", CommitId: 2, Seq: 3,
		Payload: &judgev1.Event_Timings{Timings: &judgev1.TimingsEvent{
			Phases: []*judgev1.PhaseTiming{{
				Phase:      "compile",
				DurationMs: 1200,
				CpuMs:      &cpu,
				Source:     "monitor",
				Detail:     detail,
			}},
		}},
	})

	phases, ok := frame["phases"].([]any)
	if !ok || len(phases) != 1 {
		t.Fatalf("phases = %v", frame["phases"])
	}
	phase := phases[0].(map[string]any)
	if phase["phase"] != "compile" || phase["duration_ms"] != float64(1200) {
		t.Fatalf("unexpected phase: %v", phase)
	}
	if phase["cpu_ms"] != float64(900) || phase["source"] != "monitor" {
		t.Fatalf("unexpected phase metrics: %v", phase)
	}
	detailMap, ok := phase["detail"].(map[string]any)
	if !ok || detailMap["image"] != "runner-c:latest" || detailMap["pulled"] != true {
		t.Fatalf("unexpected detail: %v", phase["detail"])
	}

	// The persistence path reads the same frame back into the Event union.
	var event Event
	raw, _ := formatEventJSON(&judgev1.Event{
		Type: "timings", CommitId: 2, Seq: 3,
		Payload: &judgev1.Event_Timings{Timings: &judgev1.TimingsEvent{
			Phases: []*judgev1.PhaseTiming{{Phase: "compile", DurationMs: 1200, CpuMs: &cpu}},
		}},
	})
	if err := json.Unmarshal(raw, &event); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(event.Phases) != 1 || event.Phases[0].CPUMS == nil || *event.Phases[0].CPUMS != 900 {
		t.Fatalf("unexpected persisted phases: %+v", event.Phases)
	}
}

func TestFormatArtifactFrame(t *testing.T) {
	frame := decodeFrame(t, &judgev1.Event{
		Type: "artifact", CommitId: 5, Seq: 6,
		Payload: &judgev1.Event_Artifact{Artifact: &judgev1.ArtifactEvent{
			Kind: "output", Url: "http://s3/x", TestCaseId: 3, State: "ready",
		}},
	})

	if frame["kind"] != "output" || frame["url"] != "http://s3/x" {
		t.Fatalf("unexpected artifact frame: %v", frame)
	}
	if frame["test_case_id"] != float64(3) || frame["state"] != "ready" {
		t.Fatalf("unexpected case artifact state: %v", frame)
	}
}

func TestFormatErrorFrame(t *testing.T) {
	frame := decodeFrame(t, &judgev1.Event{
		Type: "error", CommitId: 6, Seq: 2,
		Payload: &judgev1.Event_Error{Error: &judgev1.ErrorEvent{Message: "boom"}},
	})

	if frame["message"] != "boom" {
		t.Fatalf("message = %v", frame["message"])
	}
}

func TestFormatAlertFrame(t *testing.T) {
	details, err := structpb.NewStruct(map[string]any{
		"language":     "Python",
		"wait_seconds": 30,
	})
	if err != nil {
		t.Fatalf("NewStruct: %v", err)
	}

	frame := decodeFrame(t, &judgev1.Event{
		Type: "alert", CommitId: 9, Seq: 1,
		Payload: &judgev1.Event_Alert{Alert: &judgev1.AlertEvent{
			Severity: "critical",
			Code:     "startup_timeout",
			Message:  "the container did not start",
			Details:  details,
		}},
	})

	if frame["severity"] != "critical" || frame["code"] != "startup_timeout" {
		t.Fatalf("unexpected alert frame: %v", frame)
	}
	detailMap, ok := frame["details"].(map[string]any)
	if !ok || detailMap["language"] != "Python" || detailMap["wait_seconds"] != float64(30) {
		t.Fatalf("unexpected alert details: %v", frame["details"])
	}
}

// TestFormatKnownEventWithoutPayloadIsRejected pins that a type/payload
// mismatch is dropped by the hub instead of being persisted with empty fields,
// which could turn a real run into a server error.
func TestFormatKnownEventWithoutPayloadIsRejected(t *testing.T) {
	if _, err := formatEventJSON(&judgev1.Event{Type: "status", CommitId: 1, Seq: 1}); err == nil {
		t.Fatal("expected an error for a known type without its payload")
	}
}

// TestDecodeEventReturnsCompleteSSEFrame pins the browser contract: handlers
// write the frame verbatim, so it must carry the event name, the resume id and
// the data line, while persistence reads the same JSON payload.
func TestDecodeEventReturnsCompleteSSEFrame(t *testing.T) {
	event, frame, err := decodeEvent(&judgev1.Event{
		Type: "status", CommitId: 4, Seq: 2,
		Payload: &judgev1.Event_Status{Status: &judgev1.StatusEvent{Status: "running"}},
	})
	if err != nil {
		t.Fatalf("decodeEvent: %v", err)
	}

	text := string(frame)
	if !strings.HasPrefix(text, "event: status\nid: 2\ndata: {") || !strings.HasSuffix(text, "\n\n") {
		t.Fatalf("unexpected SSE frame: %q", text)
	}

	var parsed []SSEFrame
	if err := ParseSSE(bytes.NewReader(frame), func(f SSEFrame) error {
		parsed = append(parsed, f)
		return nil
	}); err != nil {
		t.Fatalf("ParseSSE: %v", err)
	}
	if len(parsed) != 1 || parsed[0].Event != "status" || parsed[0].ID != "2" {
		t.Fatalf("unexpected parsed frame: %+v", parsed)
	}

	if event.Type != "status" || event.CommitID != 4 || event.Seq != 2 || event.Status != "running" {
		t.Fatalf("unexpected Event: %+v", event)
	}
}

func TestFormatUnknownEventKeepsEnvelope(t *testing.T) {
	frame := decodeFrame(t, &judgev1.Event{Type: "future", CommitId: 4, Seq: 2})

	if frame["type"] != "future" || frame["commit_id"] != float64(4) || frame["seq"] != float64(2) {
		t.Fatalf("unexpected envelope: %v", frame)
	}
}
