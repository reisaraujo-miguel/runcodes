package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/runcodes-icmc/runcodes/config"
	"github.com/runcodes-icmc/runcodes/judge"
	"github.com/runcodes-icmc/runcodes/models"
	"github.com/runcodes-icmc/runcodes/services"

	"golang.org/x/net/websocket"
)

// outputSocketWriteTimeout bounds one frame write. A client that stops reading
// must not pin the handler (and the judge subscription) forever.
const outputSocketWriteTimeout = 10 * time.Second

// outputListingTimeout bounds one object-store listing. It runs while the client
// waits for a live frame, so a slow store must not stall the socket.
const outputListingTimeout = 2 * time.Second

// outputSocketKeepaliveInterval paces an empty text frame while the run has
// nothing to report. Besides keeping an idle proxy from closing the socket, the
// bounded write is the only liveness signal available: x/net/websocket does not
// expose control frames, so the server cannot ping a client that has stopped
// reading. A failed write ends the handler.
const outputSocketKeepaliveInterval = 30 * time.Second

/*
OutputFilesSnapshot is what the output-files WebSocket sends: every generated
file the owner may download, the per-case upload states, and whether the run has
ended. The last frame always has complete=true, after which the server closes.
*/
type OutputFilesSnapshot struct {
	Type      string                      `json:"type"`
	Files     []OutputFileEntry           `json:"files"`
	Artifacts []models.SubmissionArtifact `json:"artifacts"`
	Complete  bool                        `json:"complete"`
}

/*
StreamSubmissionOutputEvents upgrades GET
/api/v1/submissions/{id}/output-events to a WebSocket that pushes the generated
files and upload states. The results panel no longer polls the listing: each
judge artifact event produces one frame, and the final frame is sent when the
judge stream ends.
*/
func StreamSubmissionOutputEvents(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	commitID, ok := ownedCommitID(w, r)
	if !ok {
		return
	}

	snapshot, err := services.GetCommitSnapshot(ctx, commitID)
	if err != nil {
		writeServiceError(ctx, w, err)
		return
	}

	terminal := judge.IsTerminalStatus(snapshot.Commit.Status)

	server := websocket.Server{
		Handshake: outputSocketOriginAllowed,
		Handler: func(conn *websocket.Conn) {
			defer conn.Close()

			if terminal {
				entries, err := listOutputFileEntries(ctx, commitID)
				if err != nil {
					slog.WarnContext(ctx, "could not build the final generated-file listing",
						slog.Int64("commit_id", commitID),
						slog.String("error", err.Error()),
					)
					return
				}
				initial := outputFilesFrame(entries, snapshot.Artifacts)
				initial.Complete = true
				_ = sendOutputSnapshot(conn, initial)
				return
			}

			// Subscribe before reading the state: an artifact event that lands
			// between the read and the subscription would otherwise be lost
			// until the next upload (or the final frame).
			subscription, err := judge.Subscribe(commitID)
			if err != nil {
				// The run settled between the snapshot and the subscription.
				// Send the final state instead of closing a socket the client
				// would have to reopen.
				if errors.Is(err, judge.ErrStreamClosed) {
					sendFinalOutputSnapshot(ctx, conn, commitID)
				} else {
					slog.WarnContext(ctx, "could not subscribe to the generated-file stream",
						slog.Int64("commit_id", commitID),
						slog.String("error", err.Error()),
					)
				}
				return
			}
			defer subscription.Close()

			initialArtifacts, err := services.ListCommitArtifacts(ctx, commitID)
			if err != nil {
				slog.WarnContext(ctx, "could not read the generated-file state",
					slog.Int64("commit_id", commitID),
					slog.String("error", err.Error()),
				)
				initialArtifacts = snapshot.Artifacts
			}
			files, err := listOutputFileEntries(ctx, commitID)
			if err != nil {
				slog.WarnContext(ctx, "could not build the generated-file listing",
					slog.Int64("commit_id", commitID),
					slog.String("error", err.Error()),
				)
				return
			}
			// The listing only changes when an upload is stored, so it is reused
			// for the pending/failed frames instead of being re-read on every
			// event.
			if err := sendOutputSnapshot(conn, outputFilesFrame(files, initialArtifacts)); err != nil {
				return
			}

			// The client never sends application frames. Reading here is what
			// notices a disconnect and lets the library answer control frames.
			readErr := make(chan struct{}, 1)
			go func() {
				for {
					var message string
					if err := websocket.Message.Receive(conn, &message); err != nil {
						readErr <- struct{}{}
						return
					}
				}
			}()

			keepalive := time.NewTicker(outputSocketKeepaliveInterval)
			defer keepalive.Stop()

			for {
				select {
				case <-ctx.Done():
					return
				case <-readErr:
					return
				case <-keepalive.C:
					// An unknown frame type is ignored by the client parser.
					if err := sendOutputSnapshot(conn, OutputFilesSnapshot{Type: "keepalive"}); err != nil {
						return
					}
				case frame, ok := <-subscription.Events:
					if !ok {
						sendFinalOutputSnapshot(ctx, conn, commitID)
						return
					}
					if sseFrameEvent(frame) != "artifact" {
						continue
					}

					artifacts, err := services.ListCommitArtifacts(ctx, commitID)
					if err != nil {
						slog.WarnContext(ctx, "could not refresh generated-file state",
							slog.Int64("commit_id", commitID),
							slog.String("error", err.Error()),
						)
						continue
					}

					// Only a `ready` event means new bytes reached storage. A
					// pending or failed event changes the upload state alone, so
					// the frame carries the cached listing and skips the
					// object-store call.
					if sseFrameState(frame) == "ready" {
						files, err = listOutputFileEntries(ctx, commitID)
						if err != nil {
							slog.WarnContext(ctx, "could not refresh generated-file listing",
								slog.Int64("commit_id", commitID),
								slog.String("error", err.Error()),
							)
							continue
						}
					}
					if err := sendOutputSnapshot(conn, outputFilesFrame(files, artifacts)); err != nil {
						return
					}
				}
			}
		},
	}

	server.ServeHTTP(w, r)
}

/*
outputSocketOriginAllowed accepts the site's own origin and the configured SPA
origin (the Vite dev server while it calls the API directly). The WebSocket
library only checks that Origin parses; without this comparison another site
could open the authenticated socket.
*/
func outputSocketOriginAllowed(wsConfig *websocket.Config, r *http.Request) error {
	origin, err := websocket.Origin(wsConfig, r)
	if err != nil {
		return err
	}
	if origin == nil {
		return errors.New("websocket request has no Origin")
	}

	if strings.EqualFold(origin.Host, r.Host) {
		return nil
	}

	configured, err := url.Parse(config.Get().FrontendOrigin)
	if err != nil {
		return fmt.Errorf("invalid FRONTEND_ORIGIN: %w", err)
	}
	if strings.EqualFold(origin.Host, configured.Host) {
		return nil
	}

	return fmt.Errorf("websocket origin %q is not allowed", origin.String())
}

/*
listOutputFileEntries lists the generated files the owner may download. The
storage call is bounded: it runs while the client waits for a live frame.
*/
func listOutputFileEntries(
	ctx context.Context, commitID int64,
) ([]OutputFileEntry, error) {
	listCtx, cancel := context.WithTimeout(ctx, outputListingTimeout)
	defer cancel()

	files, err := visibleOutputFiles(listCtx, commitID)
	if err != nil {
		return nil, err
	}

	entries := make([]OutputFileEntry, 0, len(files))
	for _, file := range files {
		entries = append(entries, OutputFileEntry{Path: file.Path, Size: file.Size})
	}

	return entries, nil
}

/*
outputFilesFrame builds one frame from a file listing and the persisted upload
states. The run-level entry is only added when files exist: a commit whose every
case failed has statuses but nothing to download.
*/
func outputFilesFrame(
	files []OutputFileEntry, artifacts []models.SubmissionArtifact,
) OutputFilesSnapshot {
	if len(files) > 0 && !hasRunLevelArtifact(artifacts) {
		artifacts = append(artifacts, models.SubmissionArtifact{Kind: "output"})
	}

	return OutputFilesSnapshot{
		Type:      "outputfiles",
		Files:     files,
		Artifacts: artifacts,
	}
}

func hasRunLevelArtifact(artifacts []models.SubmissionArtifact) bool {
	for _, artifact := range artifacts {
		if artifact.TestCaseID == nil {
			return true
		}
	}
	return false
}

func sendFinalOutputSnapshot(
	ctx context.Context, conn *websocket.Conn, commitID int64,
) {
	artifacts, err := services.ListCommitArtifacts(ctx, commitID)
	if err != nil {
		slog.WarnContext(ctx, "could not read the final generated-file state",
			slog.Int64("commit_id", commitID),
			slog.String("error", err.Error()),
		)
		return
	}

	// The judge stream ended, so a pending upload will never report again.
	services.SettlePendingArtifacts("completed", artifacts)

	entries, err := listOutputFileEntries(ctx, commitID)
	if err != nil {
		slog.WarnContext(ctx, "could not build the final generated-file listing",
			slog.Int64("commit_id", commitID),
			slog.String("error", err.Error()),
		)
		return
	}
	final := outputFilesFrame(entries, artifacts)
	final.Complete = true
	_ = sendOutputSnapshot(conn, final)
}

func sendOutputSnapshot(conn *websocket.Conn, snapshot OutputFilesSnapshot) error {
	data, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}

	_ = conn.SetWriteDeadline(time.Now().Add(outputSocketWriteTimeout))
	return websocket.Message.Send(conn, string(data))
}

// sseFrameState reads the artifact state from a formatted SSE frame. The event
// hub writes the payload on a single data line, so only that line is decoded
// (and only the state field is kept).
func sseFrameState(frame []byte) string {
	const prefix = "data: "
	for _, line := range bytes.Split(frame, []byte("\n")) {
		if !bytes.HasPrefix(line, []byte(prefix)) {
			continue
		}

		var payload struct {
			State string `json:"state"`
		}
		if err := json.Unmarshal(line[len(prefix):], &payload); err != nil {
			return ""
		}
		return payload.State
	}

	return ""
}

// sseFrameEvent reads the event name from a formatted SSE frame without parsing
// its (possibly large) JSON payload.
func sseFrameEvent(frame []byte) string {
	const prefix = "event: "
	if !bytes.HasPrefix(frame, []byte(prefix)) {
		return ""
	}

	end := bytes.IndexByte(frame, '\n')
	if end < 0 {
		return ""
	}

	return strings.TrimSpace(string(frame[len(prefix):end]))
}
