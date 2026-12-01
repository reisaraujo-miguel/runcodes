package judge

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	sqlmock "github.com/DATA-DOG/go-sqlmock"

	judgev1 "github.com/runcodes-icmc/runcodes/proto/judge/v1"

	"github.com/runcodes-icmc/runcodes/database"
)

// streamingJudge serves one commit's events for the hub test. ready lets the
// test register its subscriber before the events start flowing.
type streamingJudge struct {
	judgev1.UnimplementedJudgeServiceServer
	ready  chan struct{}
	events []*judgev1.Event
}

func (s *streamingJudge) Events(
	_ *judgev1.EventsRequest, stream judgev1.JudgeService_EventsServer,
) error {
	<-s.ready

	for _, event := range s.events {
		if err := stream.Send(event); err != nil {
			return err
		}
	}

	return nil
}

// TestHubConsumesGRPCStreamAsSSE covers the transport seam end to end: the hub
// opens a real gRPC stream, persists each event, and broadcasts complete SSE
// frames (event name, id and data line) that the handlers write verbatim.
func TestHubConsumesGRPCStreamAsSSE(t *testing.T) {
	fake := &streamingJudge{
		ready: make(chan struct{}),
		events: []*judgev1.Event{
			{
				Type: "status", CommitId: 1, Seq: 1,
				Payload: &judgev1.Event_Status{Status: &judgev1.StatusEvent{
					Status: "compiling",
					At:     timestamppb.New(time.Now()),
				}},
			},
			{
				Type: "finished", CommitId: 1, Seq: 2,
				Payload: &judgev1.Event_Finished{Finished: &judgev1.FinishedEvent{
					Status:          "completed",
					NumCorrectCases: 1,
					Score:           100,
					StartedAt:       timestamppb.New(time.Now()),
					FinishedAt:      timestamppb.New(time.Now()),
				}},
			},
		},
	}
	useJudgeConfig(t, startJudge(t, fake), "")

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	previousDB := database.DB
	database.DB = db
	t.Cleanup(func() {
		database.DB = previousDB
		CloseHub(1)
		_ = db.Close()
	})

	mock.ExpectExec("UPDATE commits").
		WithArgs("compiling", int64(1)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE commits").
		WithArgs("completed", int64(1), "100", "", "", int64(1)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	sub, err := Subscribe(1)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Close()

	// The subscriber is registered now, so the fake may publish.
	close(fake.ready)

	var frames [][]byte
	for frame := range sub.Events {
		frames = append(frames, frame)
	}

	if len(frames) != 2 {
		t.Fatalf("broadcast %d frames, want 2", len(frames))
	}
	if !strings.HasPrefix(string(frames[0]), "event: status\nid: 1\ndata: ") {
		t.Fatalf("first frame is not a complete SSE frame: %q", frames[0])
	}
	if !strings.HasPrefix(string(frames[1]), "event: finished\nid: 2\ndata: ") {
		t.Fatalf("second frame is not a complete SSE frame: %q", frames[1])
	}

	// The frames must parse as SSE and carry the same JSON the browser reads.
	var parsed []SSEFrame
	if err := ParseSSE(strings.NewReader(string(frames[0])), func(frame SSEFrame) error {
		parsed = append(parsed, frame)
		return nil
	}); err != nil {
		t.Fatalf("ParseSSE: %v", err)
	}
	if len(parsed) != 1 || parsed[0].Event != "status" || parsed[0].ID != "1" {
		t.Fatalf("unexpected parsed frame: %+v", parsed)
	}
	if !strings.Contains(string(parsed[0].Data), `"status":"compiling"`) {
		t.Fatalf("unexpected status data: %s", parsed[0].Data)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("persistence did not match: %v", err)
	}
}

// closedSignal returns an already-closed channel, so a streamingJudge can stream
// without the test having to coordinate a subscriber.
func closedSignal() chan struct{} {
	ch := make(chan struct{})
	close(ch)

	return ch
}

// mockDB installs a sqlmock database for one test and restores the previous one.
func mockDB(t *testing.T) sqlmock.Sqlmock {
	t.Helper()

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}

	previous := database.DB
	database.DB = db
	t.Cleanup(func() {
		database.DB = previous
		_ = db.Close()
	})

	return mock
}

// statusEvent builds a status event for the hub stream tests.
func statusEvent(commitID, seq int64, value string) *judgev1.Event {
	return &judgev1.Event{
		Type: "status", CommitId: commitID, Seq: seq,
		Payload: &judgev1.Event_Status{Status: &judgev1.StatusEvent{Status: value}},
	}
}

// streamHub returns a bare hub for the stream tests. It deliberately never
// receives a `finished` event, so finish (and its cancel function) is not used.
func streamHub(commitID, lastSeq int64) *Hub {
	return &Hub{
		commitID: commitID,
		subs:     make(map[chan []byte]struct{}),
		lastSeq:  lastSeq,
	}
}

// TestHubStreamDropsAnEventForAnotherCommit pins that an event carrying a
// different commit id is never persisted: the row would belong to another run.
func TestHubStreamDropsAnEventForAnotherCommit(t *testing.T) {
	fake := &streamingJudge{
		ready: closedSignal(),
		events: []*judgev1.Event{
			statusEvent(2, 1, "running"),
			statusEvent(1, 1, "compiling"),
		},
	}
	useJudgeConfig(t, startJudge(t, fake), "")

	mock := mockDB(t)
	mock.ExpectExec("UPDATE commits").
		WithArgs("compiling", int64(1)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := streamHub(1, 0).stream(ctx); err != nil {
		t.Fatalf("stream returned error: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("persistence did not match: %v", err)
	}
}

// TestHubStreamSkipsDuplicateSequences pins that a replayed frame is not
// persisted or forwarded twice.
func TestHubStreamSkipsDuplicateSequences(t *testing.T) {
	fake := &streamingJudge{
		ready: closedSignal(),
		events: []*judgev1.Event{
			statusEvent(1, 1, "compiling"),
			statusEvent(1, 1, "running"),
		},
	}
	useJudgeConfig(t, startJudge(t, fake), "")

	mock := mockDB(t)
	mock.ExpectExec("UPDATE commits").
		WithArgs("compiling", int64(1)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hub := streamHub(1, 0)
	if err := hub.stream(ctx); err != nil {
		t.Fatalf("stream returned error: %v", err)
	}
	if hub.lastSeq != 1 {
		t.Fatalf("lastSeq = %d, want 1", hub.lastSeq)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("persistence did not match: %v", err)
	}
}

// TestHubStreamRejectsAMidStreamGap pins that a hole in the sequence forces a
// reconnect (so the judge replays it) instead of being silently skipped.
func TestHubStreamRejectsAMidStreamGap(t *testing.T) {
	fake := &streamingJudge{
		ready: closedSignal(),
		events: []*judgev1.Event{
			statusEvent(1, 1, "compiling"),
			statusEvent(1, 3, "running"),
		},
	}
	useJudgeConfig(t, startJudge(t, fake), "")

	mock := mockDB(t)
	mock.ExpectExec("UPDATE commits").
		WithArgs("compiling", int64(1)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := streamHub(1, 0).stream(ctx)
	if err == nil || !strings.Contains(err.Error(), "sequence gap") {
		t.Fatalf("stream error = %v, want a sequence gap", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("persistence did not match: %v", err)
	}
}

// TestHubStreamAllowsAJumpOnTheFirstFrame pins the eviction tolerance: on a
// resume, frames older than lastSeq+1 may already be gone, so the first frame
// may start anywhere after the cursor.
func TestHubStreamAllowsAJumpOnTheFirstFrame(t *testing.T) {
	fake := &streamingJudge{
		ready:  closedSignal(),
		events: []*judgev1.Event{statusEvent(1, 9, "running")},
	}
	useJudgeConfig(t, startJudge(t, fake), "")

	mock := mockDB(t)
	mock.ExpectExec("UPDATE commits").
		WithArgs("running", int64(1)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hub := streamHub(1, 5)
	if err := hub.stream(ctx); err != nil {
		t.Fatalf("stream returned error: %v", err)
	}
	if hub.lastSeq != 9 {
		t.Fatalf("lastSeq = %d, want 9", hub.lastSeq)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("persistence did not match: %v", err)
	}
}
