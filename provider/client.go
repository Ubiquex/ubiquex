// Package provider launches Terraform provider binaries and speaks the
// tfplugin gRPC protocol to them directly — v5 or v6, whichever the binary
// negotiates during the handshake (see ubiquex-knowledge/records/retired/architecture.md — Execution
// layer: dual v5/v6). No Terraform, OpenTofu, or Pulumi engine is involved.
package provider

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// defaultHandshakeTimeout bounds how long Launch waits for the provider
// binary to print its handshake line before giving up.
const defaultHandshakeTimeout = 10 * time.Second

// maxProviderMessageSize matches the message size limit real provider
// binaries configure on their gRPC servers (see grpcMaxMessageSize in
// tfprotov5/tf5server and tfprotov6/tf6server).
const maxProviderMessageSize = 256 << 20

// Option configures Launch.
type Option func(*config)

type config struct {
	handshakeTimeout time.Duration
	extraEnv         []string
	few              bool // variables, see WithOnly
	declared         []string
	dir              string
}

// WithHandshakeTimeout overrides the default wait for the plugin's
// handshake line.
func WithHandshakeTimeout(d time.Duration) Option {
	return func(c *config) { c.handshakeTimeout = d }
}

// WithEnv adds extra "KEY=VALUE" entries to the launched process's
// environment, on top of what it gets of the current process's (WithOnly) and
// the plugin magic cookie Launch always sets.
func WithEnv(vars ...string) Option {
	return func(c *config) { c.extraEnv = append(c.extraEnv, vars...) }
}

// WithOnly gives the launched process no variable of the current environment but
// those that every program needs (neededByAll) and declared, which it asked for.
// It is for ubx's own programs, whose snapshot says what they read. Without it the
// process gets the environment.
func WithOnly(declared ...string) Option {
	return func(c *config) { c.few, c.declared = true, declared }
}

// neededByAll are the variables that every program needs: where it finds other
// programs and its files, the language, the proxy and the certificates.
var neededByAll = []string{
	"PATH", "HOME", "USER", "TMPDIR",
	"LANG", "LANGUAGE",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "no_proxy", "all_proxy",
	"SSL_CERT_FILE", "SSL_CERT_DIR",
}

// secretPrefix begins the variables that hold the values of a stack's secrets, as
// core.SecretVariablePrefix. No provider gets one: a value reaches it through its
// settings or a change, where somebody has approved it.
const secretPrefix = "UBX_SECRET_"

// environment is what a process is started with, but for what Launch adds.
func (c *config) environment() []string {
	gets := slices.DeleteFunc(os.Environ(), func(set string) bool {
		name, _, _ := strings.Cut(set, "=")
		switch {
		case strings.HasPrefix(strings.ToUpper(name), secretPrefix):
			return true
		case !c.few, slices.Contains(neededByAll, name), strings.HasPrefix(name, "LC_"), strings.HasPrefix(name, "XDG_"):
			return false
		}
		return !slices.Contains(c.declared, name)
	})
	return append(gets, c.extraEnv...)
}

// WithDir sets the launched process's own working directory, overriding
// the default (inherited from the current process). Real, load-bearing
// need, not a hypothetical one: ubx-provider-dynamic (UBI-158) reads its
// own config from ".ubx/config" relative to its own process cwd at
// startup (internal/config's own doc comment explains why this can't wait
// for ConfigureProvider) — a caller launching it from a directory other
// than the target stack's own (a conformance harness's own scratch dir,
// for one real example) needs a way to point it there without changing
// the caller's own cwd, which Launch's own concurrent callers (this
// package's own tests, and any future parallel caller) cannot safely
// share as global process state.
func WithDir(dir string) Option {
	return func(c *config) { c.dir = dir }
}

// Client is a launched provider binary, connected over whichever tfplugin
// wire protocol (v5 or v6) it negotiated. Provider is protocol-agnostic;
// use Client.Provider.ProtocolVersion() if the negotiated version itself
// matters to a caller.
type Client struct {
	Provider Provider

	cmd     *exec.Cmd
	conn    *grpc.ClientConn
	stderr  *syncBuffer
	secrets Cleaner
}

// Launch starts the provider binary at path, performs the tfplugin
// handshake — advertising every protocol version ubx has a wire
// implementation for — and dials the gRPC server it reports. The returned
// Client owns the subprocess and connection; call Close when done with it.
//
// secrets takes the values of secrets out of everything the process says: the
// error of Launch, every error of Client.Provider, and Client.Stderr.
func Launch(ctx context.Context, path string, secrets Cleaner, opts ...Option) (*Client, error) {
	if secrets == nil {
		return nil, errNoCleaner
	}
	c, err := launch(ctx, path, opts...)
	if err != nil {
		return nil, cleaned(ctx, secrets, err)
	}
	c.Provider, c.secrets = cleanProvider{c.Provider, secrets}, secrets
	return c, nil
}

func launch(ctx context.Context, path string, opts ...Option) (*Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("provider %q: not started: %w", path, err)
	}
	cfg := config{handshakeTimeout: defaultHandshakeTimeout}
	for _, opt := range opts {
		opt(&cfg)
	}

	cmd := exec.Command(path)
	cmd.Dir = cfg.dir
	if wantsOwnProcessGroup(ctx) {
		setOwnProcessGroup(cmd)
	}
	cmd.Env = append(cfg.environment(), magicCookieKey+"="+magicCookieValue, "PLUGIN_PROTOCOL_VERSIONS="+supportedAppProtocolVersionsEnv())

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("provider %q: create stdout pipe: %w", path, err)
	}
	stderr := &syncBuffer{}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("provider %q: launch: %w", path, err)
	}

	line, err := readHandshakeLine(ctx, stdout, cfg.handshakeTimeout)
	if err != nil {
		_ = killAndWait(cmd)
		return nil, annotateWithStderr(fmt.Errorf("provider %q: %w", path, err), stderr)
	}

	hs, err := parseHandshakeLine(line)
	if err != nil {
		_ = killAndWait(cmd)
		return nil, annotateWithStderr(fmt.Errorf("provider %q: %w", path, err), stderr)
	}

	conn, err := grpc.NewClient(
		"passthrough:///"+path,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, hs.network, hs.addr)
		}),
		// Matches the server-side limit real provider binaries configure
		// (tfprotov5/tf5server, tfprotov6/tf6server: grpcMaxMessageSize =
		// 256<<20). A full provider schema dump (e.g. AWS) easily exceeds
		// gRPC's 4MiB default.
		grpc.WithDefaultCallOptions(
			grpc.MaxCallRecvMsgSize(maxProviderMessageSize),
			grpc.MaxCallSendMsgSize(maxProviderMessageSize),
		),
	)
	if err != nil {
		_ = killAndWait(cmd)
		return nil, fmt.Errorf("provider %q: dial %s %s: %w", path, hs.network, hs.addr, err)
	}

	p, err := newProvider(hs.appProtocolVersion, conn)
	if err != nil {
		_ = conn.Close()
		_ = killAndWait(cmd)
		return nil, fmt.Errorf("provider %q: %w", path, err)
	}

	return &Client{
		Provider: p,
		cmd:      cmd,
		conn:     conn,
		stderr:   stderr,
	}, nil
}

// Stderr returns everything the launched provider process has written to
// its own stderr so far, without the values of secrets: its log and its
// panics after a successful launch. What it wrote before a failed one is in
// Launch's error (annotateWithStderr).
func (c *Client) Stderr(ctx context.Context) string {
	said := c.stderr.String()
	if said == "" {
		return ""
	}
	return c.secrets.Clean(ctx, errors.New(said)).Error()
}

// Close tears down the gRPC connection and terminates the provider process.
func (c *Client) Close() error {
	var errs []error
	if c.conn != nil {
		if err := c.conn.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if err := killAndWait(c.cmd); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// readHandshakeLine reads a single newline-terminated line from r, bounded
// by timeout and ctx. It distinguishes a hung plugin (nothing arrives in time) from
// one that exited before writing anything (EOF with no data).
func readHandshakeLine(ctx context.Context, r io.Reader, timeout time.Duration) (string, error) {
	type result struct {
		line string
		err  error
	}
	ch := make(chan result, 1)

	go func() {
		line, err := bufio.NewReader(r).ReadString('\n')
		if err != nil && line == "" {
			ch <- result{err: err}
			return
		}
		ch <- result{line: line}
	}()

	select {
	case res := <-ch:
		if res.err != nil {
			if errors.Is(res.err, io.EOF) {
				return "", ErrPluginExited
			}
			return "", fmt.Errorf("reading plugin handshake: %w", res.err)
		}
		return res.line, nil
	case <-time.After(timeout):
		return "", ErrHandshakeTimeout
	case <-ctx.Done():
		return "", fmt.Errorf("waiting for the plugin handshake: %w", ctx.Err())
	}
}

// killAndWait terminates cmd's process, if any, and reaps it. A killed
// process reports a non-nil Wait error (signal: killed); that is expected
// and not itself a failure worth surfacing.
func killAndWait(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("kill provider process: %w", err)
	}
	_ = cmd.Wait()
	return nil
}

// annotateWithStderr appends any captured stderr output to err, since a
// provider's own diagnostics (e.g. why it refused to start) land there.
func annotateWithStderr(err error, stderr *syncBuffer) error {
	if tail := stderr.String(); tail != "" {
		return fmt.Errorf("%w\nprovider stderr: %s", err, tail)
	}
	return err
}

// syncBuffer is an io.Writer safe for concurrent Write (from the
// subprocess's stderr pump goroutine managed by os/exec) and String (from
// the caller, after or during process teardown).
type syncBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}
