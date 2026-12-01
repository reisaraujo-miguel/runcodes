// Package events provides the in-memory, replayable per-commit event bus that
// backs the judge's gRPC event stream. It is the only thing the backend needs to
// observe a run: the judge publishes status transitions, per-case results and
// the terminal `finished` event here.
package events

import (
	"log/slog"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	judgev1 "github.com/runcodes-icmc/runcodes/proto/judge/v1"

	"github.com/runcodes-icmc/judge/internal/model"
)

// Event names, carried in Event.type.
const (
	NameStatus      = "status"
	NameCompilation = "compilation"
	NameCaseResult  = "case_result"
	NameTimings     = "timings"
	NameArtifact    = "artifact"
	NameFinished    = "finished"
	NameError       = "error"
	NameAlert       = "alert"
)

const (
	// maxFrames bounds the replay buffer per commit.
	maxFrames = 1024
	// maxTopicBytes bounds the total retained payload per commit. A frame count
	// alone is not enough: a `case_result` carries the submission's own output, so
	// 1024 of them can pin hundreds of megabytes per commit, and a burst of large
	// frames also stalls subscribers, which are served while the topic is locked.
	maxTopicBytes = 16 << 20
	// subBuffer is the per-subscriber channel capacity; slow subscribers are
	// dropped rather than stalling the run (they recover from the replay buffer).
	subBuffer = 64
	// terminalSendTimeout is how long the terminal frame waits for a stalled
	// subscriber before being dropped with the rest. It is bounded so one slow
	// reader cannot hold up the run it is watching.
	terminalSendTimeout = 2 * time.Second
)

// Frame is one published event. The protobuf message carries its type, commit
// id and sequence number.
type Frame struct {
	Event *judgev1.Event
}

// Hub is a set of per-commit replayable event logs.
type Hub struct {
	mu        sync.Mutex
	topics    map[int64]*topic
	retention time.Duration
}

// New creates a Hub whose finished topics are evicted after retention.
func New(retention time.Duration) *Hub {
	if retention <= 0 {
		retention = 10 * time.Minute
	}

	return &Hub{topics: make(map[int64]*topic), retention: retention}
}

// topic is the replayable event log for one commit.
type topic struct {
	mu     sync.Mutex
	next   int64
	frames []Frame
	bytes  int
	subs   map[chan Frame]struct{}
	done   bool
	evict  *time.Timer
}

// appendFrame adds a frame to the replay buffer, evicting the oldest frames while
// either bound is exceeded. At least one frame is always kept, so a single
// oversized frame cannot push out the terminal event that follows it.
func (t *topic) appendFrame(frame Frame) {
	t.frames = append(t.frames, frame)
	t.bytes += proto.Size(frame.Event)

	for len(t.frames) > 1 && (len(t.frames) > maxFrames || t.bytes > maxTopicBytes) {
		t.bytes -= proto.Size(t.frames[0].Event)
		// Clear the slot so the evicted payload can be collected: the slice keeps
		// referencing the backing array.
		t.frames[0] = Frame{}
		t.frames = t.frames[1:]
	}
}

// topic returns the topic for a commit, creating it if needed.
func (h *Hub) topic(id int64) *topic {
	h.mu.Lock()
	defer h.mu.Unlock()

	// If the topic is already done and has been evicted, we create a new one.
	// This is safe because the old topic is no longer referenced by any subscribers
	// (they have been closed).
	t, ok := h.topics[id]
	if !ok {
		t = &topic{subs: make(map[chan Frame]struct{})}
		h.topics[id] = t
	}

	return t
}

// publish emits a new event to the topic, assigning it a sequence number and
// notifying subscribers.
func (h *Hub) publish(event *judgev1.Event) {
	id := event.GetCommitId()
	name := event.GetType()

	t := h.topic(id)

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.done {
		return
	}

	// Increment the sequence number for the new event.
	t.next++
	event.Seq = t.next

	frame := Frame{Event: event}

	// Append the new frame to the replay buffer, evicting the oldest frames if it
	// no longer fits within the frame-count or byte budget.
	t.appendFrame(frame)

	// Notify the subscribers of the new frame. A full channel means a subscriber is
	// behind: the frame is dropped for it, and it recovers from the replay buffer.
	//
	// The terminal frame is the exception: it is the one frame a client cannot
	// reconstruct from anything else, so it waits for room for a bounded time
	// instead of being lost. The wait is bounded because the topic lock is held
	// here and the run must not be held up by a stalled reader.
	terminal := name == NameFinished || name == NameError

	for ch := range t.subs {
		if terminal {
			select {
			case ch <- frame:
			case <-time.After(terminalSendTimeout):
				// Still delivered through the replay buffer, and the topic closes
				// right below, so a client that reconnects reads the result then.
			}
			continue
		}

		select {
		case ch <- frame:
		default:
			// Slow subscriber: drop; it recovers from the replay buffer.
		}
	}

	// Only `finished` terminates the topic: it is the event that carries the
	// authoritative result. `error` carries a message and is always followed by a
	// `finished`, so treating it as terminal would silently drop the terminal
	// status — and with it the real verdict, e.g. turning a timeout into a server
	// error on the backend.
	//
	// An error still arms the eviction timer, so a topic that somehow never gets
	// its `finished` (the process dying between the two publishes is the only way)
	// is reclaimed after the retention period instead of being kept forever.
	if name == NameError && t.evict == nil {
		t.evict = time.AfterFunc(h.retention, func() { h.evictTopic(id, t) })
	}

	// If the event is a terminal event (finished), mark the topic as done,
	// close all subscriber channels, and schedule eviction after the retention period.
	if name == NameFinished {
		t.done = true
		// Close every subscriber so gRPC streams return on their own; a late
		// subscriber gets the backlog from the closed-channel path in Subscribe.
		for ch := range t.subs {
			close(ch)
		}

		// Clear the subscriber map to free memory and prevent further notifications.
		t.subs = make(map[chan Frame]struct{})

		// Schedule eviction of the topic after the retention period.
		t.evict = time.AfterFunc(h.retention, func() { h.evictTopic(id, t) })
	}
}

// evictTopic removes the topic from the hub if it is still the same topic (not replaced by a new one).
func (h *Hub) evictTopic(id int64, t *topic) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.topics[id] == t {
		delete(h.topics, id)
	}
}

// Subscription is a live view of one commit's event log.
type Subscription struct {
	// Backlog holds the frames after the requested `from`, captured atomically
	// with the channel registration so no frame is lost or duplicated.
	Backlog []Frame
	Ch      <-chan Frame
	// Done is true when the topic already finished at subscribe time; the
	// channel is closed and there will be no further frames.
	Done bool

	ch     chan Frame
	cancel func()
}

// Cancel detaches the subscriber.
func (s *Subscription) Cancel() {
	if s.cancel != nil {
		s.cancel()
	}
}

// Subscribe returns the frames after `from` plus a channel of live frames.
func (h *Hub) Subscribe(id, from int64) *Subscription {
	t := h.topic(id)

	t.mu.Lock()
	defer t.mu.Unlock()

	var backlog []Frame

	// Collect frames with sequence numbers greater than `from` to form the backlog.
	for _, f := range t.frames {
		if f.Event.GetSeq() > from {
			backlog = append(backlog, f)
		}
	}

	// If the topic is already done, return a closed channel and mark the subscription as done.
	if t.done {
		ch := make(chan Frame)
		close(ch)
		return &Subscription{Backlog: backlog, Ch: ch, Done: true}
	}

	// Create a buffered channel for live frames and register it in the topic's subscriber map.
	ch := make(chan Frame, subBuffer)
	t.subs[ch] = struct{}{}

	// Define the cancel function to remove the subscriber and close the channel when called.
	sub := &Subscription{Backlog: backlog, Ch: ch}
	sub.cancel = func() {
		t.mu.Lock()
		defer t.mu.Unlock()

		// Remove the subscriber from the topic's subscriber map and close the channel.
		if _, ok := t.subs[ch]; ok {
			delete(t.subs, ch)
			close(ch)
		}
	}

	return sub
}

// --- typed publishers -------------------------------------------------------

// newEvent starts an event of the given name for a commit.
func newEvent(id int64, name string) *judgev1.Event {
	return &judgev1.Event{Type: name, CommitId: id}
}

// structPayload converts an arbitrary detail map into the protobuf Struct the
// wire contract uses. Details are supplemental: a value the conversion cannot
// represent is dropped with a warning instead of failing the run.
func structPayload(details map[string]any) *structpb.Struct {
	if len(details) == 0 {
		return nil
	}

	value, err := structpb.NewStruct(details)
	if err != nil {
		slog.Warn("dropping event details that protobuf cannot represent",
			"error", err,
		)
		return nil
	}

	return value
}

// Status publishes a `status` event (compiling|running) for a commit.
func (h *Hub) Status(id int64, status string, at time.Time) {
	event := newEvent(id, NameStatus)
	event.Payload = &judgev1.Event_Status{Status: &judgev1.StatusEvent{
		Status: status,
		At:     timestamppb.New(at),
	}}
	h.publish(event)
}

// Compilation publishes a `compilation` event for a commit, indicating whether
// compilation succeeded or failed, along with any messages or errors.
func (h *Hub) Compilation(id int64, compiled bool, message, errMsg string, at time.Time) {
	event := newEvent(id, NameCompilation)
	event.Payload = &judgev1.Event_Compilation{Compilation: &judgev1.CompilationEvent{
		Compiled: compiled,
		Message:  message,
		Error:    errMsg,
		At:       timestamppb.New(at),
	}}
	h.publish(event)
}

// CaseResult publishes a `case_result` event for a specific test case of a commit,
// including performance metrics and output details.
func (h *Hub) CaseResult(id, testCaseID int64, cpuTime, wallTime float64, memUsage int64, status, reason, statusMsg, userOutput, outputType, errMsg string) {
	event := newEvent(id, NameCaseResult)
	event.Payload = &judgev1.Event_CaseResult{CaseResult: &judgev1.CaseResultEvent{
		TestCaseId:     testCaseID,
		CpuTime:        cpuTime,
		WallTime:       wallTime,
		MemUsage:       memUsage,
		Status:         status,
		Reason:         reason,
		StatusMessage:  statusMsg,
		UserOutput:     userOutput,
		UserOutputType: outputType,
		ErrorMessage:   errMsg,
	}}
	h.publish(event)
}

// Timings publishes a `timings` event with the measured phases of a run. It is
// not terminal: the judge sends it immediately before `finished` (or before a
// failure's terminal event), and the backend persists the rows idempotently.
func (h *Hub) Timings(id int64, phases []model.PhaseTiming) {
	if len(phases) == 0 {
		return
	}

	payload := make([]*judgev1.PhaseTiming, 0, len(phases))
	for _, phase := range phases {
		item := &judgev1.PhaseTiming{
			Phase:      phase.Phase,
			DurationMs: phase.Duration.Milliseconds(),
			Source:     phase.Source,
			Detail:     structPayload(phase.Detail),
		}
		if phase.HasCPU {
			cpu := phase.CPU.Milliseconds()
			item.CpuMs = &cpu
		}
		if phase.HasMemPeak {
			mem := phase.MemPeak
			item.MemPeakBytes = &mem
		}
		if !phase.StartedAt.IsZero() {
			item.StartedAt = timestamppb.New(phase.StartedAt)
		}
		if !phase.FinishedAt.IsZero() {
			item.FinishedAt = timestamppb.New(phase.FinishedAt)
		}
		payload = append(payload, item)
	}

	event := newEvent(id, NameTimings)
	event.Payload = &judgev1.Event_Timings{Timings: &judgev1.TimingsEvent{
		Phases: payload,
	}}
	h.publish(event)
}

// Artifact publishes an `artifact` event for a commit, indicating the kind of artifact and its URL.
func (h *Hub) Artifact(id int64, kind, url string) {
	event := newEvent(id, NameArtifact)
	event.Payload = &judgev1.Event_Artifact{Artifact: &judgev1.ArtifactEvent{
		Kind: kind,
		Url:  url,
	}}
	h.publish(event)
}

// ArtifactCase publishes an `artifact` event for one test case and the state of
// its upload, so the client can replace a placeholder with the download link.
func (h *Hub) ArtifactCase(id, testCaseID int64, state, kind, url string) {
	event := newEvent(id, NameArtifact)
	event.Payload = &judgev1.Event_Artifact{Artifact: &judgev1.ArtifactEvent{
		Kind:       kind,
		Url:        url,
		TestCaseId: testCaseID,
		State:      state,
	}}
	h.publish(event)
}

// ArtifactCaseFailed publishes a failed per-case `artifact` event with the
// reason there is no download. limitBytes is only meaningful for a commit-budget
// failure; other reasons pass zero.
func (h *Hub) ArtifactCaseFailed(
	id, testCaseID int64, reason string, limitBytes int64, kind, url string,
) {
	event := newEvent(id, NameArtifact)
	event.Payload = &judgev1.Event_Artifact{Artifact: &judgev1.ArtifactEvent{
		Kind:       kind,
		Url:        url,
		TestCaseId: testCaseID,
		State:      ArtifactFailed,
		Reason:     reason,
		LimitBytes: limitBytes,
	}}
	h.publish(event)
}

// Artifact states, as sent on a per-case `artifact` event.
const (
	ArtifactPending = "pending"
	ArtifactReady   = "ready"
	ArtifactFailed  = "failed"
)

// Artifact failure reasons. They are stable wire values; the frontend turns them
// into the sentence shown in place of the download link.
const (
	// ArtifactReasonBudgetExceeded: the commit published its total byte budget,
	// so this case's files were not stored.
	ArtifactReasonBudgetExceeded = "commit_artifact_budget_exceeded"
	// ArtifactReasonUploadFailed: object storage rejected or lost the upload.
	ArtifactReasonUploadFailed = "upload_failed"
	// ArtifactReasonStorageUnavailable: the publisher refused the upload before
	// it started (a full queue or a degraded store).
	ArtifactReasonStorageUnavailable = "storage_unavailable"
	// ArtifactReasonFileTooLarge: every file exceeded the case's own limit, so
	// nothing could be published.
	ArtifactReasonFileTooLarge = "file_too_large"
	// ArtifactReasonNothingToPublish: the collection directory held no regular
	// file to publish (only directories, symlinks or special files).
	ArtifactReasonNothingToPublish = "nothing_to_publish"
	// ArtifactReasonUploadInterrupted: the backend knows the upload was pending
	// when the run ended, so it will never finish.
	ArtifactReasonUploadInterrupted = "upload_interrupted"
)

// Finished publishes the terminal `finished` event for a commit, including the final status, score,
// and compilation messages.
func (h *Hub) Finished(id int64, status string, numCorrect int, score float64, message, errMsg string, startedAt, finishedAt time.Time) {
	event := newEvent(id, NameFinished)
	event.Payload = &judgev1.Event_Finished{Finished: &judgev1.FinishedEvent{
		Status:             status,
		NumCorrectCases:    int64(numCorrect),
		Score:              score,
		CompilationMessage: message,
		CompilationError:   errMsg,
		StartedAt:          timestamppb.New(startedAt),
		FinishedAt:         timestamppb.New(finishedAt),
	}}
	h.publish(event)
}

// Error publishes an `error` event for a commit, indicating a diagnostic error
// that precedes the terminal `finished` event.
func (h *Hub) Error(id int64, message string) {
	event := newEvent(id, NameError)
	event.Payload = &judgev1.Event_Error{Error: &judgev1.ErrorEvent{
		Message: message,
	}}
	h.publish(event)
}

// Alert publishes an `alert` event for a commit: a condition the administrators
// must see (severity, a stable code, and structured details). It is published
// before the terminal event, because the hub stops accepting frames once the
// commit finishes. Details have the same JSON-representable, float64-number
// constraint as model.RunTimings.RecordDetail.
func (h *Hub) Alert(id int64, severity, code, message string, details map[string]any) {
	event := newEvent(id, NameAlert)
	event.Payload = &judgev1.Event_Alert{Alert: &judgev1.AlertEvent{
		Severity: severity,
		Code:     code,
		Message:  message,
		Details:  structPayload(details),
	}}
	h.publish(event)
}
