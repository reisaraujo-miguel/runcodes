// Package podman wraps the podman v6 REST bindings: connection, image
// provisioning and the container lifecycle used by the runner.
package podman

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"sync"
	"time"

	spec "github.com/opencontainers/runtime-spec/specs-go"
	"go.podman.io/podman/v6/pkg/bindings"
	"go.podman.io/podman/v6/pkg/bindings/containers"
	"go.podman.io/podman/v6/pkg/bindings/images"
	"go.podman.io/podman/v6/pkg/specgen"
)

// CommitLabel marks every container the judge creates, so leftover runs can be
// found and pruned after a judge restart.
const CommitLabel = "io.runcodes.commit"

// Client talks to a rootless podman service over its socket.
type Client struct {
	uri     string
	limits  Limits
	mu      sync.Mutex
	ensured map[string]bool
}

// New creates a client for the given connection URI (e.g.
// "unix:///run/user/1000/podman/podman.sock"). An empty URI lets the bindings
// fall back to $CONTAINER_HOST or the default socket.
//
// limits are applied to every container the client creates; pass Limits{} to
// leave the runtime defaults in place (not recommended outside development).
func New(uri string, limits Limits) *Client {
	return &Client{uri: uri, limits: limits, ensured: make(map[string]bool)}
}

// Connect returns a context carrying the podman connection.
func (c *Client) Connect(ctx context.Context) (context.Context, error) {
	conn, err := bindings.NewConnection(ctx, c.uri)
	if err != nil {
		return nil, fmt.Errorf("connect to podman: %w%s", err, socketAdvice(c.uri))
	}
	return conn, nil
}

/*
socketAdvice explains a failed unix-socket connection in terms of the state an
operator has to fix, or returns "" when there is nothing to add.

The judge reaches podman through a socket that Compose bind-mounts into this
container when the container is created, and a bind mount pins whatever it
pointed at. A socket created after the container is therefore not visible (the
mount is a directory), and one that was recreated afterwards is an inode nothing
listens on any more. Both are reported as "connection refused" from inside the
container, so the path's own state is what tells them apart.
*/
func socketAdvice(uri string) string {
	path, ok := strings.CutPrefix(uri, "unix://")
	if !ok || path == "" {
		return ""
	}

	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Sprintf(": %s does not exist in this container. Start the socket on the host "+
			"(systemctl --user start podman.socket) and recreate the judge container "+
			"(docker compose up -d --force-recreate judge)", path)
	case err != nil:
		return ""
	case info.IsDir():
		return fmt.Sprintf(": %s is a directory, not a socket: this container was created before "+
			"the socket existed, so the mount never saw it. Start the socket on the host "+
			"(systemctl --user start podman.socket) and recreate the judge container "+
			"(docker compose up -d --force-recreate judge)", path)
	case info.Mode()&fs.ModeSocket == 0:
		return fmt.Sprintf(": %s is not a socket (%s). Start the socket on the host and "+
			"recreate the judge container (docker compose up -d --force-recreate judge)",
			path, info.Mode().Type())
	}

	return fmt.Sprintf(": %s exists but refuses connections, which is how a socket that was "+
		"restarted after this container was created looks from inside it (the mount still "+
		"points at the old one). Recreate the judge container "+
		"(docker compose up -d --force-recreate judge)", path)
}

// Ready reports whether the podman service responds (used by the Ready RPC
// and the /readyz HTTP probe).
//
// The handshake inside Connect is the whole check: establishing the connection
// issues GET /_ping, so a client that comes back without an error has already
// proved the API server answers. That costs about a millisecond.
//
// It deliberately does not call system.Version. That endpoint is podman's
// `podman info` path on the server: it execs conmon and the OCI runtime and
// reads the image and container store. Measured at ~200ms on a warm dev host
// and ~700ms in production, it dominated /readyz, so both the blackbox probe
// and the backend's pre-submission check paid it on every call. Readiness needs
// "can I talk to the runtime", not a full inventory of it.
func (c *Client) Ready(ctx context.Context) error {
	_, err := c.Connect(ctx)
	return err
}

/*
PruneLeftovers removes containers created by previous judge runs. A judge that
restarts while a run is in flight leaves an exited (or still running) container
behind; without this sweep it keeps the cgroup, the writable layer and a name
that a retry has to remove by hand.

A running container younger than olderThan is left alone: in a rolling restart
the previous judge may still be using it. Exited containers are always removed.
*/
func (c *Client) PruneLeftovers(ctx context.Context, olderThan time.Duration) (int, error) {
	conn, err := c.Connect(ctx)
	if err != nil {
		return 0, fmt.Errorf("connect to podman: %w", err)
	}

	all := true
	list, err := containers.List(conn, &containers.ListOptions{
		All:     &all,
		Filters: map[string][]string{"label": {CommitLabel}},
	})
	if err != nil {
		return 0, fmt.Errorf("list leftover containers: %w", err)
	}

	removed := 0
	var errs []error
	for _, leftover := range list {
		if !leftover.Exited && !leftover.Created.IsZero() &&
			time.Since(leftover.Created) <= olderThan {
			continue
		}
		if _, err := containers.Remove(conn, leftover.ID,
			new(containers.RemoveOptions).WithForce(true).WithVolumes(true),
		); err != nil {
			errs = append(errs, fmt.Errorf("remove %s: %w", leftover.ID, err))
			continue
		}
		removed++
	}

	return removed, errors.Join(errs...)
}

// EnsureImage makes sure the image is present locally, pulling it if needed.
// It reports whether this call performed the pull, so callers can distinguish a
// cold image from an image already in the local store.
func (c *Client) EnsureImage(ctx context.Context, image string) (bool, error) {
	// avoid pulling the same image multiple times in parallel
	c.mu.Lock()
	// check again after acquiring the lock, in case another goroutine pulled it
	already := c.ensured[image]
	c.mu.Unlock()

	if already {
		return false, nil
	}

	conn, err := c.Connect(ctx)
	if err != nil {
		return false, err
	}

	// check if the image exists locally
	exists, err := images.Exists(conn, image, nil)
	if err != nil {
		return false, fmt.Errorf("check image %s: %w", image, err)
	}

	// pull the image if it does not exist
	pulled := false
	if !exists {
		if _, err := images.Pull(conn, image, nil); err != nil {
			return false, fmt.Errorf("pull image %s: %w", image, err)
		}
		pulled = true
	}

	c.mu.Lock()
	c.ensured[image] = true
	c.mu.Unlock()

	return pulled, nil
}

// RemoveByName force-removes a container by name if it exists. Used before
// creating a run so a container orphaned by a previous crash cannot block the
// new one with a name conflict.
func (c *Client) RemoveByName(ctx context.Context, name string) error {
	conn, err := c.Connect(ctx)
	if err != nil {
		return err
	}

	exists, err := containers.Exists(conn, name, nil)
	if err != nil {
		return fmt.Errorf("check container %s: %w", name, err)
	}

	if !exists {
		return nil
	}

	// force-remove the container and its anonymous volumes; ignore errors if it was already removed
	if _, err := containers.Remove(conn, name, new(containers.RemoveOptions).WithForce(true).WithVolumes(true)); err != nil {
		return fmt.Errorf("remove stale container %s: %w", name, err)
	}

	return nil
}

// RunConfig describes a container to create.
type RunConfig struct {
	Name        string
	Image       string
	MountSource string // host directory bind-mounted at /root
	Labels      map[string]string
}

// Container is a created container.
type Container struct {
	ID  string
	cfg RunConfig
	// conn carries the podman connection; request contexts are derived from it.
	conn context.Context
	// createdAt is when this process created the container. It bounds the log
	// replay (see Logs): the container cannot have logged anything before it.
	createdAt time.Time
}

// Create creates (but does not start) a container running the image's default
// command with the workspace mounted at /root.
func (c *Client) Create(ctx context.Context, rc RunConfig) (*Container, error) {
	conn, err := c.Connect(ctx)
	if err != nil {
		return nil, err
	}

	// create the container with the spec
	resp, err := containers.CreateWithSpec(conn, specFor(rc, c.limits), nil)
	if err != nil {
		return nil, fmt.Errorf("create container: %w", err)
	}

	return &Container{ID: resp.ID, cfg: rc, conn: conn, createdAt: time.Now()}, nil
}

// containerUmask is the umask every graded run starts with.
//
// The run's image is non-root (see `docs-site/docs/services/judge.md#isolation`): it runs as a
// system user, which rootless podman maps to a subuid — a different uid from
// the judge's, and one the judge is not allowed to chmod. Everything a run
// creates therefore has to be world-writable for the judge to be able to grade
// and delete it. With the default umask, the harness's own `outputfiles`
// directory, a compiler's build tree and the caches the toolchains put in
// $HOME are all 0755 and owned by that subuid: the judge can read them but not
// unlink inside them, so removing the workspace fails (a retried run then
// aborts at "clean workspace") and the shared exec directory grows without
// bound. The workspace is 0777 and belongs to a single run at a time, so
// nothing here was private from the container to begin with.
const containerUmask = "0000"

// The root filesystem is read-only; these are the only writable tmpfs mounts.
// /tmp is for compiler and runtime scratch files, /run for tools that expect a
// writable runtime directory. Both are sized so a submission cannot fill host
// memory through them.
const (
	defaultTmpfsBytes = 256 << 20
	runTmpfsBytes     = 16 << 20
)

// specFor renders the spec of a graded run's container. Everything that keeps a
// submission inside it — namespaces, the missing network, the cgroup limits, the
// mount options — is decided here, and the function is separate from Create so
// those decisions can be asserted without a podman daemon.
func specFor(rc RunConfig, limits Limits) *specgen.SpecGenerator {
	s := specgen.NewSpecGenerator(rc.Image, false)
	s.Name = rc.Name
	s.Labels = rc.Labels
	// These namespaces are documented as mandatory; explicit private mode
	// matches what a plain `podman run` would use.
	s.PidNS = specgen.Namespace{NSMode: specgen.Private}
	s.UtsNS = specgen.Namespace{NSMode: specgen.Private}
	s.IpcNS = specgen.Namespace{NSMode: specgen.Private}
	// The monitor samples the container's own cgroup (memory.current) for the
	// memory peak. With the host cgroup namespace - the rootful default - the
	// path in /proc/self/cgroup is not the one mounted inside the container, so
	// the sample fails and the report falls back to the command's peak RSS. A
	// private namespace makes the container's cgroup the root of /sys/fs/cgroup,
	// which is the file the monitor looks for.
	s.CgroupNS = specgen.Namespace{NSMode: specgen.Private}
	// Graded code is untrusted, so it gets no network at all: the default
	// namespace would let a submission reach the internet (mining, exfiltrating
	// test-case inputs, fetching reference answers) and the services on the
	// compose network, including Postgres and SeaweedFS.
	s.NetNS = specgen.Namespace{NSMode: specgen.NoNetwork}
	// PR_SET_NO_NEW_PRIVS, which is inherited by everything the harness starts.
	// Without it a setuid binary or a file capability in any language image
	// would hand the submission privileges the monitor does not have — the
	// premise the whole in-container limit story rests on being false.
	noNewPrivileges := true
	s.NoNewPrivileges = &noNewPrivileges
	// Drop the runtime's default capability set. The runner images run as a
	// non-root user, but a compromised image or a rootful runtime must not leave
	// CAP_CHOWN/NET_RAW/... available to submitted code.
	s.CapDrop = []string{"ALL"}
	// Bound memory, PIDs and CPU from outside the container; the in-container
	// monitor is advisory because the submission shares its privileges.
	// DisableCgroups is a CI-only escape hatch for hosts without cgroup
	// delegation; it must never be set in production.
	if limits.DisableCgroups {
		s.CgroupsMode = "disabled"
	} else {
		s.ResourceLimits = limits.Resources()
	}
	// See containerUmask: without it the judge cannot clean up what the run
	// wrote, because the container's uid is not the judge's.
	s.Umask = containerUmask

	// Freeze the image filesystem. The workspace is the only writable bind
	// mount; compilers and runtimes get size-capped scratch space instead of a
	// writable image, so a submission cannot modify the harness or persist
	// anything outside its own run.
	readOnly := true
	s.ReadOnlyFilesystem = &readOnly
	// Do not let podman add its own uncapped /tmp: the explicit mounts below are
	// the only writable tmpfs and both carry a size option.
	readWriteTmpfs := false
	s.ReadWriteTmpfs = &readWriteTmpfs

	tmpfsBytes := limits.TmpfsBytes
	if tmpfsBytes <= 0 {
		tmpfsBytes = defaultTmpfsBytes
	}
	s.Mounts = []spec.Mount{
		{
			Type:        "bind",
			Source:      rc.MountSource,
			Destination: "/root",
			// "z" relabels the workspace for container access (required on
			// SELinux hosts, ignored elsewhere); without it the container's
			// user cannot write to the bind mount even at 0777.
			Options: []string{"rw", "z"},
		},
		{
			Type:        "tmpfs",
			Destination: "/tmp",
			Options: []string{
				"rw", "nosuid", "nodev", fmt.Sprintf("size=%d", tmpfsBytes),
			},
		},
		{
			Type:        "tmpfs",
			Destination: "/run",
			Options: []string{
				"rw", "nosuid", "nodev", fmt.Sprintf("size=%d", runTmpfsBytes),
			},
		},
	}

	return s
}

// Start starts the container.
func (ct *Container) Start(ctx context.Context) error {
	// use a 30-second timeout for starting the container; it should be fast
	reqCtx, cancel := context.WithTimeout(ct.conn, 30*time.Second)
	defer cancel()

	if err := containers.Start(reqCtx, ct.ID, nil); err != nil {
		return fmt.Errorf("start container: %w", err)
	}

	return nil
}

// LogStream yields the container's merged stdout/stderr lines.
type LogStream struct {
	Lines <-chan string
	// Err reports the terminal error of the log request (nil on clean EOF).
	Err <-chan error

	cancel context.CancelFunc
}

// Logs follows the container's logs, line-buffered.
//
// The request is bounded by `since` for a reason that is not obvious: without
// it, podman's journald reader seeks the journal's oldest entry and walks
// forward to the live end before it delivers anything
// (libpod/container_log_linux.go, readFromJournal). That walk costs a few
// hundred milliseconds on a warm journal and seconds on a long-lived one, and it
// happens on every run — it used to show up as the `startup` phase, delivering a
// fast container's whole output in one burst. A timestamp the container cannot
// have logged before makes podman seek by time instead.
func (ct *Container) Logs(ctx context.Context) *LogStream {
	// derive a cancellable context from the container's connection context
	streamCtx, cancel := context.WithCancel(ct.conn)

	stdout := make(chan string, 256)
	stderr := make(chan string, 256)
	lines := make(chan string, 256)
	logErr := make(chan error, 1)

	options := ct.logOptions()

	go func() {
		defer close(stdout)
		defer close(stderr)

		logErr <- containers.Logs(streamCtx, ct.ID, options, stdout, stderr)

		close(logErr)
	}()

	// merge stdout and stderr into a single line stream
	var wg sync.WaitGroup
	wg.Go(func() { emitLines(stdout, lines) })
	wg.Go(func() { emitLines(stderr, lines) })
	go func() { wg.Wait(); close(lines) }()

	return &LogStream{Lines: lines, Err: logErr, cancel: cancel}
}

// logReplayMargin widens the `since` bound of the log request. The request is
// made a moment after the container is created, so a couple of seconds is a
// generous margin for the judge's clock and journald's.")
const logReplayMargin = 2 * time.Second

/*
logOptions is the log-follow request for this container, separate from Logs so
the bounds can be asserted without a podman daemon.
*/
func (ct *Container) logOptions() *containers.LogOptions {
	since := ct.createdAt
	if since.IsZero() {
		// A Container built without Create (tests): fall back to now, which is
		// still safe because the request is made after the container started.
		since = time.Now()
	}

	return new(containers.LogOptions).
		WithFollow(true).
		WithStdout(true).
		WithStderr(true).
		WithTail("all").
		WithSince(since.Add(-logReplayMargin).UTC().Format(time.RFC3339Nano))
}

// Close stops following the logs.
func (ls *LogStream) Close() {
	if ls.cancel != nil {
		ls.cancel()
	}
}

const (
	// maxLineBytes bounds a single container log line. The output is produced by
	// untrusted code: without a bound, one program writing gigabytes to stdout
	// without a newline would grow the judge's heap until the process is killed,
	// taking every other concurrent run down with it.
	maxLineBytes = 64 * 1024

	// truncatedMarker replaces the tail of an over-long line, so a run's log says
	// what happened instead of silently showing a shortened line.
	truncatedMarker = "...[truncated]"
)

// emitLines splits arbitrary chunks into complete lines, emitting at most
// maxLineBytes per line and discarding the remainder of an over-long one.
func emitLines(in <-chan string, out chan<- string) {
	// buf holds the current partial line; it is reused between lines so the
	// splitting stays linear in the number of bytes received.
	var buf []byte
	// truncated is set once the current line overflowed, until its newline
	// arrives: the rest of that line is dropped rather than buffered.
	truncated := false

	emit := func(line []byte) {
		out <- strings.TrimRight(string(line), "\r")
	}

	for chunk := range in {
		for len(chunk) > 0 {
			i := strings.IndexByte(chunk, '\n') // find the next newline
			if i < 0 {
				// No complete line in this chunk: buffer it, unless the line is
				// already over the bound and only waiting for its newline.
				if !truncated {
					buf = append(buf, chunk...)
					if len(buf) > maxLineBytes {
						emit(append(buf[:maxLineBytes:maxLineBytes], truncatedMarker...))
						truncated = true
					}
				}
				break
			}

			// A complete line ends at i.
			switch {
			case truncated:
				// The head of this line was already reported and its tail dropped.
			case len(buf)+i > maxLineBytes:
				buf = append(buf, chunk[:i]...)
				emit(append(buf[:maxLineBytes:maxLineBytes], truncatedMarker...))
			default:
				emit(append(buf, chunk[:i]...))
			}

			buf = buf[:0]
			truncated = false
			chunk = chunk[i+1:]
		}
	}

	// Send any remaining partial line in the buffer, unless it was already
	// reported as truncated.
	if !truncated && len(buf) > 0 {
		emit(buf)
	}
}

// Wait blocks until the container exits or the timeout elapses.
func (ct *Container) Wait(timeout time.Duration) (int32, error) {
	reqCtx, cancel := context.WithTimeout(ct.conn, timeout)
	defer cancel()

	// wait for the container to exit and get its exit code
	code, err := containers.Wait(reqCtx, ct.ID, nil)
	if err != nil {
		return code, fmt.Errorf("wait container: %w", err)
	}

	return code, nil
}

// Kill force-stops the container.
func (ct *Container) Kill(ctx context.Context) error {
	// The podman client is carried in ct.conn, not in the caller's context.
	// Derive from the connection and detach its cancellation: cleanup must still
	// work after the run context that created the container is cancelled.
	reqCtx, cancel := context.WithTimeout(context.WithoutCancel(ct.conn), 15*time.Second)
	defer cancel()

	// send SIGKILL to the container; this is a last resort if it does not exit cleanly
	if err := containers.Kill(reqCtx, ct.ID, new(containers.KillOptions).WithSignal("SIGKILL")); err != nil {
		return fmt.Errorf("kill container: %w", err)
	}

	return nil
}

// Remove deletes the container (and its anonymous volumes).
func (ct *Container) Remove(ctx context.Context) error {
	reqCtx, cancel := context.WithTimeout(context.WithoutCancel(ct.conn), 30*time.Second)
	defer cancel()

	// force-remove the container and its anonymous volumes; ignore errors if it was already removed
	if _, err := containers.Remove(reqCtx, ct.ID, new(containers.RemoveOptions).WithForce(true).WithVolumes(true)); err != nil {
		return fmt.Errorf("remove container: %w", err)
	}

	return nil
}
