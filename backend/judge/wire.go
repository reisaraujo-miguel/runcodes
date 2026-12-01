package judge

import (
	"encoding/json"
	"fmt"
	"time"

	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	judgev1 "github.com/runcodes-icmc/runcodes/proto/judge/v1"
)

/*
The judge sends typed protobuf events. The backend relays them to the browser in
the SSE frames its endpoint has always carried, so the public stream is
unchanged by the transport migration: `formatEventJSON` renders the same keys,
with the same presence rules, that the judge used to serialize itself, and
`decodeEvent` wraps that JSON in a complete SSE frame.

Persistence reads the same JSON back into Event, which keeps the storage code
and the redaction path identical to the HTTP/SSE implementation.
*/

// frameEnvelope is the common part of every browser frame.
type frameEnvelope struct {
	Type     string `json:"type"`
	CommitID int64  `json:"commit_id"`
	Seq      int64  `json:"seq"`
}

type statusFrame struct {
	frameEnvelope
	Status string    `json:"status"`
	At     time.Time `json:"at"`
}

type compilationFrame struct {
	frameEnvelope
	Compiled bool      `json:"compiled"`
	Message  string    `json:"message"`
	Error    string    `json:"error"`
	At       time.Time `json:"at"`
}

type caseResultFrame struct {
	frameEnvelope
	TestCaseID     int64   `json:"test_case_id"`
	CPUTime        float64 `json:"cpu_time"`
	WallTime       float64 `json:"wall_time"`
	MemUsage       int64   `json:"mem_usage"`
	Status         string  `json:"status"`
	Reason         string  `json:"reason,omitempty"`
	StatusMessage  string  `json:"status_message"`
	UserOutput     string  `json:"user_output"`
	UserOutputType string  `json:"user_output_type"`
	ErrorMessage   string  `json:"error_message"`
}

type phaseFrame struct {
	Phase        string         `json:"phase"`
	DurationMS   int64          `json:"duration_ms"`
	CPUMS        *int64         `json:"cpu_ms,omitempty"`
	MemPeakBytes *int64         `json:"mem_peak_bytes,omitempty"`
	StartedAt    *time.Time     `json:"started_at,omitempty"`
	FinishedAt   *time.Time     `json:"finished_at,omitempty"`
	Source       string         `json:"source,omitempty"`
	Detail       map[string]any `json:"detail,omitempty"`
}

type timingsFrame struct {
	frameEnvelope
	Phases []phaseFrame `json:"phases"`
}

type artifactFrame struct {
	frameEnvelope
	Kind       string `json:"kind"`
	URL        string `json:"url"`
	TestCaseID int64  `json:"test_case_id,omitempty"`
	State      string `json:"state,omitempty"`
	Reason     string `json:"reason,omitempty"`
	LimitBytes int64  `json:"limit_bytes,omitempty"`
}

type finishedFrame struct {
	frameEnvelope
	Status             string    `json:"status"`
	NumCorrectCases    int64     `json:"num_correct_cases"`
	Score              float64   `json:"score"`
	CompilationMessage string    `json:"compilation_message"`
	CompilationError   string    `json:"compilation_error"`
	StartedAt          time.Time `json:"started_at"`
	FinishedAt         time.Time `json:"finished_at"`
}

type errorFrame struct {
	frameEnvelope
	Message string `json:"message"`
}

type alertFrame struct {
	frameEnvelope
	Severity string         `json:"severity"`
	Code     string         `json:"code"`
	Message  string         `json:"message"`
	Details  map[string]any `json:"details,omitempty"`
}

/*
formatEventJSON renders one judge event as the JSON payload of the
browser-facing SSE frame.

The envelope's type is authoritative. An event the backend does not know (for
example one a newer judge added) is still relayed with its envelope only:
PersistEvent already ignores unknown types, and dropping it here would hide the
forward-compatibility signal from the logs.
*/
func formatEventJSON(event *judgev1.Event) ([]byte, error) {
	envelope := frameEnvelope{
		Type:     event.GetType(),
		CommitID: event.GetCommitId(),
		Seq:      event.GetSeq(),
	}

	switch payload := event.GetPayload().(type) {
	case *judgev1.Event_Status:
		return json.Marshal(statusFrame{
			frameEnvelope: envelope,
			Status:        payload.Status.GetStatus(),
			At:            protoTime(payload.Status.GetAt()),
		})

	case *judgev1.Event_Compilation:
		return json.Marshal(compilationFrame{
			frameEnvelope: envelope,
			Compiled:      payload.Compilation.GetCompiled(),
			Message:       payload.Compilation.GetMessage(),
			Error:         payload.Compilation.GetError(),
			At:            protoTime(payload.Compilation.GetAt()),
		})

	case *judgev1.Event_CaseResult:
		result := payload.CaseResult
		return json.Marshal(caseResultFrame{
			frameEnvelope:  envelope,
			TestCaseID:     result.GetTestCaseId(),
			CPUTime:        result.GetCpuTime(),
			WallTime:       result.GetWallTime(),
			MemUsage:       result.GetMemUsage(),
			Status:         result.GetStatus(),
			Reason:         result.GetReason(),
			StatusMessage:  result.GetStatusMessage(),
			UserOutput:     result.GetUserOutput(),
			UserOutputType: result.GetUserOutputType(),
			ErrorMessage:   result.GetErrorMessage(),
		})

	case *judgev1.Event_Timings:
		phases := payload.Timings.GetPhases()
		rendered := make([]phaseFrame, 0, len(phases))
		for _, phase := range phases {
			rendered = append(rendered, phaseFrame{
				Phase:        phase.GetPhase(),
				DurationMS:   phase.GetDurationMs(),
				CPUMS:        phase.CpuMs,
				MemPeakBytes: phase.MemPeakBytes,
				StartedAt:    optionalProtoTime(phase.GetStartedAt()),
				FinishedAt:   optionalProtoTime(phase.GetFinishedAt()),
				Source:       phase.GetSource(),
				Detail:       structMap(phase.GetDetail()),
			})
		}
		return json.Marshal(timingsFrame{
			frameEnvelope: envelope,
			Phases:        rendered,
		})

	case *judgev1.Event_Artifact:
		return json.Marshal(artifactFrame{
			frameEnvelope: envelope,
			Kind:          payload.Artifact.GetKind(),
			URL:           payload.Artifact.GetUrl(),
			TestCaseID:    payload.Artifact.GetTestCaseId(),
			State:         payload.Artifact.GetState(),
			Reason:        payload.Artifact.GetReason(),
			LimitBytes:    payload.Artifact.GetLimitBytes(),
		})

	case *judgev1.Event_Finished:
		finished := payload.Finished
		return json.Marshal(finishedFrame{
			frameEnvelope:      envelope,
			Status:             finished.GetStatus(),
			NumCorrectCases:    finished.GetNumCorrectCases(),
			Score:              finished.GetScore(),
			CompilationMessage: finished.GetCompilationMessage(),
			CompilationError:   finished.GetCompilationError(),
			StartedAt:          protoTime(finished.GetStartedAt()),
			FinishedAt:         protoTime(finished.GetFinishedAt()),
		})

	case *judgev1.Event_Error:
		return json.Marshal(errorFrame{
			frameEnvelope: envelope,
			Message:       payload.Error.GetMessage(),
		})

	case *judgev1.Event_Alert:
		return json.Marshal(alertFrame{
			frameEnvelope: envelope,
			Severity:      payload.Alert.GetSeverity(),
			Code:          payload.Alert.GetCode(),
			Message:       payload.Alert.GetMessage(),
			Details:       structMap(payload.Alert.GetDetails()),
		})

	default:
		// A known type without its payload would be persisted with empty fields
		// and could turn a real run into an error, so it is rejected instead of
		// relayed. An unknown type (a newer judge's addition) is forward
		// compatible: PersistEvent logs and ignores it.
		if isKnownEventType(event.GetType()) {
			return nil, fmt.Errorf(
				"judge event %q carries an unexpected payload %T",
				event.GetType(), event.GetPayload(),
			)
		}

		return json.Marshal(envelope)
	}
}

// isKnownEventType reports whether the backend knows the event's payload schema.
func isKnownEventType(eventType string) bool {
	switch eventType {
	case "status", "compilation", "case_result", "timings", "artifact",
		"finished", "error", "alert":
		return true
	default:
		return false
	}
}

// protoTime converts a required timestamp. A missing one renders as the zero
// time, matching encoding/json's rendering of a zero time.Time in the old
// payloads; judge events always carry one.
func protoTime(ts *timestamppb.Timestamp) time.Time {
	if ts == nil {
		return time.Time{}
	}

	return ts.AsTime()
}

// optionalProtoTime converts an optional timestamp, keeping its absence visible
// in the JSON (the field is omitted) exactly as the old judge payloads did.
func optionalProtoTime(ts *timestamppb.Timestamp) *time.Time {
	if ts == nil {
		return nil
	}

	value := ts.AsTime()

	return &value
}

// structMap converts a protobuf Struct back into the plain map the browser
// frames and the database columns expect.
func structMap(value *structpb.Struct) map[string]any {
	if value == nil {
		return nil
	}

	return value.AsMap()
}
