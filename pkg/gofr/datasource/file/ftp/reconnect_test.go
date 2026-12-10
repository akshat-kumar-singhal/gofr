package ftp

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jlaffaye/ftp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"gofr.dev/pkg/gofr/datasource/file"
)

// dropProxy forwards control connections to the test FTP server and can cut them, which is
// what an idle timeout, a server restart or a network drop looks like to the client. Data
// connections use the port the server announces and do not pass through it.
type dropProxy struct {
	ln     net.Listener
	target string

	count  atomic.Int32
	refuse atomic.Bool

	mu    sync.Mutex
	pairs []net.Conn
}

func startDropProxy(t *testing.T, targetPort int) *dropProxy {
	t.Helper()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	p := &dropProxy{ln: ln, target: fmt.Sprintf("127.0.0.1:%d", targetPort)}

	t.Cleanup(func() {
		_ = ln.Close()

		p.drop()
	})

	go p.serve(t.Context())

	return p
}

func (p *dropProxy) port() int {
	addr, _ := p.ln.Addr().(*net.TCPAddr)

	return addr.Port
}

func (p *dropProxy) accepted() int { return int(p.count.Load()) }

func (p *dropProxy) setRefuse(v bool) { p.refuse.Store(v) }

func (p *dropProxy) serve(ctx context.Context) {
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}

		p.count.Add(1)

		if p.refuse.Load() {
			_ = client.Close()

			continue
		}

		upstream, err := (&net.Dialer{}).DialContext(ctx, "tcp", p.target)
		if err != nil {
			_ = client.Close()

			continue
		}

		p.mu.Lock()
		p.pairs = append(p.pairs, client, upstream)
		p.mu.Unlock()

		go func() {
			_, _ = io.Copy(upstream, client)
			_ = upstream.Close()
		}()

		go func() {
			_, _ = io.Copy(client, upstream)
			_ = client.Close()
		}()
	}
}

// drop closes every live control connection, on both sides, before it returns.
func (p *dropProxy) drop() {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, c := range p.pairs {
		_ = c.Close()
	}

	p.pairs = nil
}

// connectViaProxy starts a test FTP server, puts a dropProxy in front of it and connects an
// adapter through the proxy. The adapter's first connection is the proxy's first accept.
func connectViaProxy(t *testing.T) (a *storageAdapter, p *dropProxy, dir string) {
	t.Helper()

	server, dir, cleanup := setupTestFTPServer(t)
	t.Cleanup(cleanup)

	p = startDropProxy(t, server.Port)

	a = &storageAdapter{cfg: getTestConfig(p.port())}
	require.NoError(t, a.Connect(t.Context()))
	require.Equal(t, 1, p.accepted())

	return a, p, dir
}

type reconnectCase struct {
	desc  string
	setup func(t *testing.T, dir string)
	call  func(t *testing.T, a *storageAdapter) error
	check func(t *testing.T, dir string)
}

func reconnectCases() []reconnectCase {
	return []reconnectCase{
		{
			desc: "StatObject",
			setup: func(t *testing.T, dir string) {
				t.Helper()
				createTestFile(t, dir, "f.txt", []byte("data"))
			},
			call: func(t *testing.T, a *storageAdapter) error {
				t.Helper()

				info, err := a.StatObject(t.Context(), "f.txt")
				if err == nil {
					assert.Equal(t, int64(4), info.Size)
				}

				return err
			},
		},
		{
			desc: "StatObject of a directory",
			setup: func(t *testing.T, dir string) {
				t.Helper()
				require.NoError(t, os.Mkdir(filepath.Join(dir, "sub"), 0o750))
			},
			call: func(t *testing.T, a *storageAdapter) error {
				t.Helper()

				info, err := a.StatObject(t.Context(), "sub/")
				if err == nil {
					assert.True(t, info.IsDir)
				}

				return err
			},
		},
		{
			desc: "ListObjects",
			setup: func(t *testing.T, dir string) {
				t.Helper()
				createTestFile(t, dir, "f.txt", []byte("data"))
			},
			call: func(t *testing.T, a *storageAdapter) error {
				t.Helper()

				objects, err := a.ListObjects(t.Context(), "")
				if err == nil {
					assert.Equal(t, []string{"f.txt"}, objects)
				}

				return err
			},
		},
		{
			desc: "ListDir",
			setup: func(t *testing.T, dir string) {
				t.Helper()
				createTestFile(t, dir, "f.txt", []byte("data"))
			},
			call: func(t *testing.T, a *storageAdapter) error {
				t.Helper()

				objects, _, err := a.ListDir(t.Context(), "")
				if err == nil {
					assert.Len(t, objects, 1)
				}

				return err
			},
		},
	}
}

func seedDataFile(t *testing.T, dir string) {
	t.Helper()

	createTestFile(t, dir, "f.txt", []byte("data"))
}

func reconnectWriteCases() []reconnectCase {
	return []reconnectCase{
		{
			desc:  "DeleteObject",
			setup: seedDataFile,
			call: func(t *testing.T, a *storageAdapter) error {
				t.Helper()

				return a.DeleteObject(t.Context(), "f.txt")
			},
			check: func(t *testing.T, dir string) {
				t.Helper()
				assert.NoFileExists(t, filepath.Join(dir, "f.txt"))
			},
		},
		{
			desc:  "CopyObject",
			setup: seedDataFile,
			call: func(t *testing.T, a *storageAdapter) error {
				t.Helper()

				return a.CopyObject(t.Context(), "f.txt", "copy.txt")
			},
			check: func(t *testing.T, dir string) {
				t.Helper()
				assert.FileExists(t, filepath.Join(dir, "copy.txt"))
			},
		},
		{
			desc: "writer Close",
			call: func(t *testing.T, a *storageAdapter) error {
				t.Helper()

				w := a.NewWriter(t.Context(), "new.txt")
				_, _ = w.Write([]byte("data"))

				return w.Close()
			},
			check: func(t *testing.T, dir string) {
				t.Helper()

				got, err := os.ReadFile(filepath.Join(dir, "new.txt"))
				require.NoError(t, err)
				assert.Equal(t, "data", string(got))
			},
		},
		{
			desc: "Mkdir",
			call: func(t *testing.T, a *storageAdapter) error {
				t.Helper()

				return a.makeDir(t.Context(), "newdir")
			},
			check: func(t *testing.T, dir string) {
				t.Helper()
				assert.DirExists(t, filepath.Join(dir, "newdir"))
			},
		},
	}
}

func TestStorageAdapter_ReconnectAfterServerDrop(t *testing.T) {
	for _, tc := range append(reconnectCases(), reconnectWriteCases()...) {
		t.Run(tc.desc, func(t *testing.T) {
			a, p, dir := connectViaProxy(t)

			if tc.setup != nil {
				tc.setup(t, dir)
			}

			p.drop()

			require.NoError(t, tc.call(t, a))

			if tc.check != nil {
				tc.check(t, dir)
			}

			assert.Equal(t, 2, p.accepted(), "one redial for the drop")
		})
	}
}

func TestStorageAdapter_WriterCreatedBeforeDrop(t *testing.T) {
	a, p, dir := connectViaProxy(t)

	w := a.NewWriter(t.Context(), "new.txt")

	p.drop()

	_, err := w.Write([]byte("first,"))
	require.NoError(t, err)

	_, err = w.Write([]byte("second"))
	require.NoError(t, err)

	require.NoError(t, w.Close())

	got, err := os.ReadFile(filepath.Join(dir, "new.txt"))
	require.NoError(t, err)
	assert.Equal(t, "first,second", string(got), "the retry sends the whole buffer")
	assert.Equal(t, 2, p.accepted())
}

func TestStorageAdapter_Reconnect421(t *testing.T) {
	login := map[string]string{"USER": "331 password required", "PASS": "230 logged in", "TYPE": "200 ok"}

	expired := map[string]string{}
	healthy := map[string]string{}

	for k, v := range login {
		expired[k] = v
		healthy[k] = v
	}

	expired["DELE"] = "421 Timeout."
	healthy["DELE"] = "250 ok"

	port, accepted := startFakeFTPServerSeq(t, []map[string]string{expired, healthy})

	a := &storageAdapter{cfg: getTestConfig(port)}
	require.NoError(t, a.Connect(t.Context()))

	require.NoError(t, a.DeleteObject(t.Context(), "f.txt"))
	assert.Equal(t, 2, accepted())
}

func TestStorageAdapter_NoRedialOnServerReply(t *testing.T) {
	tests := []struct {
		desc   string
		reply  string
		expErr error
	}{
		{desc: "not found", reply: "550 not found", expErr: errObjectNotFound},
		{desc: "denied", reply: "553 denied", expErr: errFailedToDeleteObject},
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			port, accepted := startFakeFTPServerSeq(t, []map[string]string{{
				"USER": "331 password required", "PASS": "230 logged in", "TYPE": "200 ok", "DELE": tc.reply,
			}})

			a := &storageAdapter{cfg: getTestConfig(port)}
			require.NoError(t, a.Connect(t.Context()))

			err := a.DeleteObject(t.Context(), "f.txt")

			require.ErrorIs(t, err, tc.expErr)
			assert.Equal(t, 1, accepted())
		})
	}
}

func TestStorageAdapter_RedialFailsThenRecovers(t *testing.T) {
	a, p, dir := connectViaProxy(t)

	createTestFile(t, dir, "f.txt", []byte("data"))

	p.drop()
	p.setRefuse(true)

	_, err := a.StatObject(t.Context(), "f.txt")

	require.Error(t, err)
	require.ErrorContains(t, err, "failed to dial FTP server", "the redial error is reported")
	require.ErrorContains(t, err, errFailedToGetObjectAttrs.Error(), "so is the operation error")

	// The old connection stays in place and is closed, so the next call fails fast and dials again.
	_, err = a.StatObject(t.Context(), "f.txt")

	require.Error(t, err)
	require.ErrorIs(t, err, net.ErrClosed)

	before := p.accepted()

	p.setRefuse(false)

	info, err := a.StatObject(t.Context(), "f.txt")

	require.NoError(t, err)
	assert.Equal(t, int64(4), info.Size)
	assert.Equal(t, before+1, p.accepted())
}

func TestStorageAdapter_ConcurrentCallersRedialOnce(t *testing.T) {
	a, p, dir := connectViaProxy(t)

	createTestFile(t, dir, "f.txt", []byte("data"))

	p.drop()

	const workers = 8

	errs := make([]error, workers)

	finishWithin(t, 20*time.Second, func(require.TestingT) {
		var wg sync.WaitGroup

		for i := range workers {
			wg.Go(func() {
				_, errs[i] = a.StatObject(t.Context(), "f.txt")
			})
		}

		wg.Wait()
	})

	for i, err := range errs {
		require.NoError(t, err, "caller #%d", i)
	}

	assert.Equal(t, 2, p.accepted(), "the callers share one redial")
}

func TestIsConnLost(t *testing.T) {
	tests := []struct {
		desc string
		err  error
		exp  bool
	}{
		{desc: "EOF", err: io.EOF, exp: true},
		{desc: "unexpected EOF", err: io.ErrUnexpectedEOF, exp: true},
		{desc: "closed connection", err: net.ErrClosed, exp: true},
		{desc: "wrapped broken pipe", err: &net.OpError{Op: "write", Err: os.NewSyscallError("write", syscall.EPIPE)}, exp: true},
		{desc: "wrapped reset", err: fmt.Errorf("read: %w", syscall.ECONNRESET), exp: true},
		{desc: "421 reply", err: &textproto.Error{Code: ftp.StatusNotAvailable, Msg: "Timeout."}, exp: true},
		{desc: "wrapped 421 reply", err: fmt.Errorf("x: %w", &textproto.Error{Code: 421}), exp: true},
		{desc: "read timeout", err: &net.OpError{Op: "read", Err: os.NewSyscallError("read", syscall.ETIMEDOUT)}, exp: true},
		{desc: "write host unreachable", err: &net.OpError{Op: "write", Err: os.NewSyscallError("write", syscall.EHOSTUNREACH)}, exp: true},
		{desc: "refused dial", err: &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}},
		{desc: "nil", err: nil},
		{desc: "550 reply", err: errTest550},
		{desc: "553 reply", err: &textproto.Error{Code: 553, Msg: "denied"}},
		{desc: "object not found", err: errObjectNotFound},
		{desc: "dial error", err: errTestDial550},
		{desc: "generic", err: errTestGeneric},
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			assert.Equal(t, tc.exp, isConnLost(tc.err))
		})
	}
}

func TestOpen_AfterServerDrop(t *testing.T) {
	server, dir, cleanup := setupTestFTPServer(t)
	defer cleanup()

	createTestFile(t, dir, "file.txt", []byte("hello"))

	p := startDropProxy(t, server.Port)

	ctrl := gomock.NewController(t)
	logger := file.NewMockLogger(ctrl)
	metrics := file.NewMockMetrics(ctrl)

	logger.EXPECT().Debug(gomock.Any()).AnyTimes()
	logger.EXPECT().Debugf(gomock.Any(), gomock.Any()).AnyTimes()
	logger.EXPECT().Infof(gomock.Any(), gomock.Any()).AnyTimes()
	logger.EXPECT().Warnf(gomock.Any(), gomock.Any()).AnyTimes()
	logger.EXPECT().Errorf(gomock.Any(), gomock.Any()).AnyTimes()
	metrics.EXPECT().NewHistogram(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	metrics.EXPECT().RecordHistogram(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()

	fs := New(getTestConfig(p.port()))
	fs.UseLogger(logger)
	fs.UseMetrics(metrics)
	fs.Connect()

	p.drop()

	f, err := fs.Open("file.txt")
	require.NoError(t, err)

	got, err := io.ReadAll(f)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	assert.Equal(t, "hello", string(got))

	p.drop()

	info, err := fs.Stat("file.txt")
	require.NoError(t, err)
	assert.Equal(t, int64(5), info.Size())
}
