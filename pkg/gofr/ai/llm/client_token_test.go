package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gofr.dev/pkg/gofr/ai"
	"gofr.dev/pkg/gofr/datasource"
)

var errNoToken = errors.New("token exchange failed")

// authRecorder keeps the Authorization header of every request, in order.
type authRecorder struct {
	mu     sync.Mutex
	values []string
}

func (a *authRecorder) add(v string) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.values = append(a.values, v)
}

func (a *authRecorder) all() []string {
	a.mu.Lock()
	defer a.mu.Unlock()

	return append([]string(nil), a.values...)
}

// tokenServer accepts chat, stream, embedding and health requests and records their tokens.
func tokenServer(auth *authRecorder) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.add(r.Header.Get("Authorization"))

		if r.URL.Path == "/embeddings" {
			_, _ = io.WriteString(w, `{"data":[{"embedding":[1]}]}`)
			return
		}

		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"hi"}}]}`)
	}))
}

// countingSource returns token-1, token-2 and so on.
func countingSource(calls *atomic.Int32) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		return fmt.Sprintf("token-%d", calls.Add(1)), nil
	}
}

func userMessage() []ai.Message {
	return []ai.Message{{Role: ai.RoleUser, Content: "hi"}}
}

func TestClient_TokenSource_AskedOncePerCall(t *testing.T) {
	var (
		auth  authRecorder
		calls atomic.Int32
	)

	srv := tokenServer(&auth)
	defer srv.Close()

	c := testClient(t, OpenAI, srv.URL)
	c.TokenSource = countingSource(&calls)

	_, err := c.Chat(t.Context(), userMessage())
	require.NoError(t, err)

	s, err := c.Stream(t.Context(), userMessage())
	require.NoError(t, err)
	require.NoError(t, s.Close())

	_, err = c.Embed(t.Context(), []string{"a"})
	require.NoError(t, err)

	assert.Equal(t, datasource.StatusUp, c.HealthCheck(t.Context()).Status)

	assert.Equal(t, []string{"Bearer token-1", "Bearer token-2", "Bearer token-3", "Bearer token-4"}, auth.all())
	assert.Equal(t, int32(4), calls.Load())
}

func TestClient_TokenSource_RetryReusesToken(t *testing.T) {
	var (
		auth  authRecorder
		calls atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.add(r.Header.Get("Authorization"))

		if len(auth.all()) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)

			return
		}

		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"hi"}}]}`)
	}))
	defer srv.Close()

	c := testClient(t, OpenAI, srv.URL)
	c.TokenSource = countingSource(&calls)

	_, err := c.Chat(t.Context(), userMessage())
	require.NoError(t, err)

	assert.Equal(t, []string{"Bearer token-1", "Bearer token-1"}, auth.all())
	assert.Equal(t, int32(1), calls.Load())
}

func TestClient_TokenSource_FailureSendsNothing(t *testing.T) {
	tests := []struct {
		desc   string
		source func(context.Context) (string, error)
		exp    error
	}{
		{"error", func(context.Context) (string, error) { return "", errNoToken }, errNoToken},
		{"empty token", func(context.Context) (string, error) { return "", nil }, errEmptyToken},
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			var auth authRecorder

			srv := tokenServer(&auth)
			defer srv.Close()

			c := testClient(t, OpenAI, srv.URL)
			c.apiKey = "static-key" // must not be used as a fallback
			c.TokenSource = tc.source

			_, err := c.Chat(t.Context(), userMessage())
			require.ErrorIs(t, err, tc.exp)
			require.ErrorIs(t, err, errTokenSource)

			_, err = c.Stream(t.Context(), userMessage())
			require.ErrorIs(t, err, tc.exp)

			_, err = c.Embed(t.Context(), []string{"a"})
			require.ErrorIs(t, err, tc.exp)

			assert.Equal(t, datasource.StatusDown, c.HealthCheck(t.Context()).Status)
			assert.Empty(t, auth.all(), "no request may be sent")
		})
	}
}

// A token can be longer than the part of the body kept in the error, so a cut-off token is redacted too.
func TestClient_TokenSource_RedactedInErrors(t *testing.T) {
	for _, token := range []string{"short-lived-token", "long-token-" + strings.Repeat("abcdefgh", 100)} {
		t.Run(fmt.Sprintf("%d characters", len(token)), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, "rejected header: Bearer "+token)
			}))
			defer srv.Close()

			c := testClient(t, OpenAI, srv.URL)
			c.TokenSource = func(context.Context) (string, error) { return token, nil }

			_, chatErr := c.Chat(t.Context(), userMessage())
			_, streamErr := c.Stream(t.Context(), userMessage())

			for _, err := range []error{chatErr, streamErr} {
				require.ErrorIs(t, err, errUnexpectedStatus)
				assert.Contains(t, err.Error(), "rejected header: Bearer [REDACTED]")
				assert.NotContains(t, err.Error(), token[:minPartialSecret])
			}
		})
	}
}

func TestClient_TokenSource_ConfiguredKeyNotRead(t *testing.T) {
	t.Setenv("LLM_PROVIDER", "groq")
	t.Setenv("LLM_API_KEY", "generic")
	t.Setenv("OPENAI_API_KEY", "openai-key")

	var calls atomic.Int32

	logger := &warnLogger{}

	c := &Client{Provider: OpenAI, Model: "m", BaseURL: "http://localhost", TokenSource: countingSource(&calls)}
	c.UseLogger(logger)
	c.UseMetrics(nil)
	c.UseConfig(envConfig{})
	c.Connect()

	assert.Empty(t, c.apiKey)
	assert.Empty(t, logger.warnings, "the ignored LLM_API_KEY is expected here")
	assert.Zero(t, calls.Load(), "no token is needed before the first call")
}

func TestClient_TokenSource_ConcurrentCalls(t *testing.T) {
	const callers = 20

	var (
		auth  authRecorder
		calls atomic.Int32
		wg    sync.WaitGroup
	)

	srv := tokenServer(&auth)
	defer srv.Close()

	c := testClient(t, OpenAI, srv.URL)
	c.TokenSource = countingSource(&calls)

	for range callers {
		wg.Go(func() {
			_, err := c.Chat(t.Context(), userMessage())
			assert.NoError(t, err)
		})
	}

	wg.Wait()

	exp := make([]string, callers)
	for i := range exp {
		exp[i] = fmt.Sprintf("Bearer token-%d", i+1)
	}

	assert.ElementsMatch(t, exp, auth.all(), "each call sends its own token")
}
