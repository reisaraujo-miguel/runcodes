package events

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	judgev1 "github.com/runcodes-icmc/runcodes/proto/judge/v1"

	"github.com/runcodes-icmc/judge/internal/model"
)

func TestPublishAndSubscribe(t *testing.T) {
	h := New(time.Minute)
	sub := h.Subscribe(1, 0)
	defer sub.Cancel()
	if sub.Done {
		t.Fatal("a fresh topic must not be done")
	}

	at := time.Now()
	h.Status(1, "compiling", at)

	select {
	case frame := <-sub.Ch:
		if frame.Event.GetType() != NameStatus || frame.Event.GetSeq() != 1 {
			t.Fatalf("unexpected frame: %+v", frame.Event)
		}
		if got := frame.Event.GetStatus().GetStatus(); got != "compiling" {
			t.Fatalf("status = %q, want compiling", got)
		}
		if got := frame.Event.GetStatus().GetAt().AsTime(); !got.Equal(at) {
			t.Fatalf("at = %v, want %v", got, at)
		}
	case <-time.After(time.Second):
		t.Fatal("no frame received")
	}
}

func TestBacklogReplay(t *testing.T) {
	h := New(time.Minute)
	h.Status(7, "compiling", time.Now())
	h.Status(7, "running", time.Now())

	sub := h.Subscribe(7, 1) // resume after seq 1
	defer sub.Cancel()
	if len(sub.Backlog) != 1 || sub.Backlog[0].Event.GetSeq() != 2 {
		t.Fatalf("unexpected backlog: %+v", sub.Backlog)
	}
}

// TestErrorDoesNotSwallowFinished pins the terminal-event contract: a run failure
// publishes `error` and then `finished`, and the `finished` event carries the
// authoritative status (a timeout, say). Treating `error` as terminal would drop
// it and leave the backend recording a server error instead.
func TestErrorDoesNotSwallowFinished(t *testing.T) {
	h := New(time.Minute)
	sub := h.Subscribe(4, 0)
	defer sub.Cancel()

	h.Error(4, "timed out waiting for \"run.done\"")
	h.Finished(4, "timeout", 0, 0, "", "", time.Now(), time.Now())

	var names []string
	for frame := range sub.Ch { // closed by the finished event
		names = append(names, frame.Event.GetType())
	}

	if len(names) != 2 || names[0] != NameError || names[1] != NameFinished {
		t.Fatalf("frames = %v, want [error finished]", names)
	}

	// The terminal status must be visible to a late subscriber too.
	late := h.Subscribe(4, 0)
	if !late.Done {
		t.Fatal("subscribing after finished should report Done")
	}

	var last Frame
	for _, f := range late.Backlog {
		last = f
	}
	if last.Event.GetType() != NameFinished ||
		last.Event.GetFinished().GetStatus() != "timeout" {
		t.Fatalf("unexpected terminal frame: %+v", last.Event)
	}
}

func TestFinishedClosesSubscribers(t *testing.T) {
	h := New(time.Minute)
	sub := h.Subscribe(3, 0)

	h.Finished(3, "completed", 1, 100, "", "", time.Now(), time.Now())

	var frames []Frame
	for frame := range sub.Ch { // channel must close after the terminal event
		frames = append(frames, frame)
	}
	if len(frames) != 1 || frames[0].Event.GetType() != NameFinished {
		t.Fatalf("unexpected frames: %+v", frames)
	}

	late := h.Subscribe(3, 0)
	if !late.Done {
		t.Fatal("subscribing to a finished topic should report Done")
	}
	if len(late.Backlog) != 1 {
		t.Fatalf("late subscriber should get the backlog: %+v", late.Backlog)
	}
}

// TestReplayBufferIsBoundedByBytes pins the memory bound: the frame count alone
// would let a run with large per-case outputs pin hundreds of megabytes.
func TestReplayBufferIsBoundedByBytes(t *testing.T) {
	h := New(time.Minute)

	// Each frame is a quarter of the byte budget; the frame count stays far below
	// maxFrames, so only the byte bound can evict anything.
	payload := make([]byte, maxTopicBytes/4)
	for i := range payload {
		payload[i] = 'x'
	}
	for i := 0; i < 8; i++ {
		h.CaseResult(1, int64(i), 0, 0, 0, "correct", "", "", string(payload), "text", "")
	}

	sub := h.Subscribe(1, 0)
	defer sub.Cancel()

	var total int
	for _, f := range sub.Backlog {
		total += proto.Size(f.Event)
	}

	if total > maxTopicBytes {
		t.Fatalf("retained %d bytes, want at most %d", total, maxTopicBytes)
	}
	if len(sub.Backlog) >= 8 {
		t.Fatalf("expected older frames to be evicted, kept %d", len(sub.Backlog))
	}

	// The newest frame must always survive.
	last := sub.Backlog[len(sub.Backlog)-1]
	if got := last.Event.GetCaseResult().GetTestCaseId(); got != 7 {
		t.Fatalf("the newest frame was evicted: case %d", got)
	}
}

// TestTerminalFrameWaitsForASlowSubscriber pins the one frame a client cannot
// reconstruct: a subscriber that is behind still receives the terminal event (if
// it starts reading within the bounded wait) instead of losing the result.
func TestTerminalFrameWaitsForASlowSubscriber(t *testing.T) {
	h := New(time.Minute)
	sub := h.Subscribe(6, 0)
	defer sub.Cancel()

	// Fill the subscriber's buffer without reading, so the channel is full.
	for i := 0; i < subBuffer; i++ {
		h.Status(6, "running", time.Now())
	}

	// Publish the terminal frame, then start reading: the publish only completes
	// once there is room, so the finished event cannot be dropped for lack of it.
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.Finished(6, "completed", 1, 100, "", "", time.Now(), time.Now())
	}()

	var finished bool
	for frame := range sub.Ch {
		if frame.Event.GetType() == NameFinished {
			finished = true
		}
	}

	if !finished {
		t.Fatal("the terminal frame was dropped for a subscriber that was reading")
	}

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the terminal publish never completed")
	}
}

func TestTimingsPayload(t *testing.T) {
	h := New(time.Minute)
	sub := h.Subscribe(9, 0)
	defer sub.Cancel()

	h.Timings(9, []model.PhaseTiming{{
		Phase:    model.PhaseCompile,
		Duration: 1200 * time.Millisecond,
		CPU:      900 * time.Millisecond,
		HasCPU:   true,
		Source:   "monitor",
	}})

	frame := <-sub.Ch
	phases := frame.Event.GetTimings().GetPhases()
	if len(phases) != 1 {
		t.Fatalf("phases = %d, want 1", len(phases))
	}
	phase := phases[0]
	if phase.GetPhase() != model.PhaseCompile {
		t.Errorf("phase = %q, want %q", phase.GetPhase(), model.PhaseCompile)
	}
	if phase.GetDurationMs() != 1200 {
		t.Errorf("duration_ms = %d, want 1200", phase.GetDurationMs())
	}
	if phase.GetCpuMs() != 900 {
		t.Errorf("cpu_ms = %d, want 900", phase.GetCpuMs())
	}
	if phase.GetSource() != "monitor" {
		t.Errorf("source = %q, want monitor", phase.GetSource())
	}
}

func TestCaseResultPayload(t *testing.T) {
	h := New(time.Minute)
	sub := h.Subscribe(5, 0)
	defer sub.Cancel()

	h.CaseResult(5, 11, 0.25, 0.5, 1024, "correct", "", "", "ok", "text", "")

	frame := <-sub.Ch
	result := frame.Event.GetCaseResult()
	if result == nil {
		t.Fatal("case_result payload is missing")
	}
	if result.GetTestCaseId() != 11 {
		t.Errorf("test_case_id = %d, want 11", result.GetTestCaseId())
	}
	if result.GetCpuTime() != 0.25 {
		t.Errorf("cpu_time = %v, want 0.25", result.GetCpuTime())
	}
	if result.GetMemUsage() != 1024 {
		t.Errorf("mem_usage = %d, want 1024", result.GetMemUsage())
	}
	if result.GetStatus() != "correct" {
		t.Errorf("status = %q, want correct", result.GetStatus())
	}
	if result.GetUserOutput() != "ok" {
		t.Errorf("user_output = %q, want ok", result.GetUserOutput())
	}
}

// An alert is not terminal: it is published before the terminal event and must
// reach the backend with its severity, code and details intact.
func TestAlertPayload(t *testing.T) {
	h := New(time.Minute)
	sub := h.Subscribe(9, 0)
	defer sub.Cancel()

	h.Alert(9, model.AlertSeverityCritical, model.AlertStartupTimeout,
		"the container did not start",
		map[string]any{"language": "Python", "wait_seconds": 30},
	)

	select {
	case frame := <-sub.Ch:
		if frame.Event.GetType() != NameAlert {
			t.Fatalf("frame type = %q, want alert", frame.Event.GetType())
		}
		alert := frame.Event.GetAlert()
		if alert.GetSeverity() != model.AlertSeverityCritical {
			t.Errorf("severity = %q", alert.GetSeverity())
		}
		if alert.GetCode() != model.AlertStartupTimeout {
			t.Errorf("code = %q", alert.GetCode())
		}
		details := alert.GetDetails().AsMap()
		if details["language"] != "Python" {
			t.Errorf("details.language = %v", details["language"])
		}
		if details["wait_seconds"] != float64(30) {
			t.Errorf("details.wait_seconds = %v", details["wait_seconds"])
		}

		// The alert must not close the topic: the run still ends with finished,
		// which is the event that closes the subscription.
		h.Finished(9, "server_error", 0, 0, "", "", time.Now(), time.Now())

		deadline := time.After(time.Second)
		for {
			select {
			case _, ok := <-sub.Ch:
				if !ok {
					return
				}
			case <-deadline:
				t.Fatal("the finished event did not close the subscription")
			}
		}
	case <-time.After(time.Second):
		t.Fatal("no alert frame received")
	}
}

// TestPublishAssignsSequencesPerCommit pins that the sequence is per topic, so a
// reconnecting client resumes correctly even with other runs in flight.
func TestPublishAssignsSequencesPerCommit(t *testing.T) {
	h := New(time.Minute)
	h.Status(1, "compiling", time.Now())
	h.Status(2, "running", time.Now())
	h.Status(1, "running", time.Now())

	sub := h.Subscribe(1, 0)
	defer sub.Cancel()

	var seqs []int64
	for _, frame := range sub.Backlog {
		seqs = append(seqs, frame.Event.GetSeq())
	}
	if len(seqs) != 2 || seqs[0] != 1 || seqs[1] != 2 {
		t.Fatalf("sequences = %v, want [1 2]", seqs)
	}
}

// TestUnknownEventPayloadIsStillPublished pins that the envelope is authoritative:
// an event the hub does not know still reaches the stream for the backend to
// ignore or log, instead of being dropped here.
func TestUnknownEventPayloadIsStillPublished(t *testing.T) {
	h := New(time.Minute)
	sub := h.Subscribe(1, 0)
	defer sub.Cancel()

	h.publish(&judgev1.Event{Type: "future", CommitId: 1})

	frame := <-sub.Ch
	if frame.Event.GetType() != "future" || frame.Event.GetSeq() != 1 {
		t.Fatalf("unexpected frame: %+v", frame.Event)
	}
}
