package scylladb

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

type ctxTestKey string

const ctxTestValueKey ctxTestKey = "with-ctx"

// carriesCtxValue matches only a context derived from the one the test passed in, so a call that
// swapped in context.Background() on the way to the driver does not satisfy the expectation.
func carriesCtxValue() gomock.Matcher {
	return gomock.Cond(func(x any) bool {
		c, ok := x.(context.Context)

		return ok && c.Value(ctxTestValueKey) == "yes"
	})
}

// Test_WithCtxMethods_PassContextToDriver asserts that every *WithCtx method hands the caller's ctx to
// the session, which binds it to the gocql query or batch. Before the fix the session methods took no
// ctx (scylladb.go QueryWithCtx/ExecWithCtx/ExecCASWithCtx/ExecuteBatchWithCtx/ExecuteBatchCASWithCtx),
// so a canceled request or an expired deadline never reached the driver.
func Test_WithCtxMethods_PassContextToDriver(t *testing.T) {
	const stmt = "SELECT 1"

	tests := []struct {
		desc string
		run  func(ctx context.Context, c *Client, d *mockDependencies) error
	}{
		{"QueryWithCtx", func(ctx context.Context, c *Client, d *mockDependencies) error {
			var ids []int

			d.mockSession.EXPECT().Query(carriesCtxValue(), stmt).Return(d.mockQuery)
			d.mockQuery.EXPECT().Iter().Return(d.mockIter)
			d.mockIter.EXPECT().NumRows().Return(0)
			d.mockIter.EXPECT().Close().Return(nil)

			return c.QueryWithCtx(ctx, &ids, stmt)
		}},
		{"ExecWithCtx", func(ctx context.Context, c *Client, d *mockDependencies) error {
			d.mockSession.EXPECT().Query(carriesCtxValue(), stmt).Return(d.mockQuery)
			d.mockQuery.EXPECT().Exec().Return(nil)

			return c.ExecWithCtx(ctx, stmt)
		}},
		{"ExecCASWithCtx", func(ctx context.Context, c *Client, d *mockDependencies) error {
			var name string

			d.mockSession.EXPECT().Query(carriesCtxValue(), stmt).Return(d.mockQuery)
			d.mockQuery.EXPECT().ScanCAS(&name).Return(true, nil)

			_, err := c.ExecCASWithCtx(ctx, &name, stmt)

			return err
		}},
		{"ExecuteBatchWithCtx", func(ctx context.Context, c *Client, d *mockDependencies) error {
			d.mockSession.EXPECT().executeBatch(carriesCtxValue(), d.mockBatch).Return(nil)

			return c.ExecuteBatchWithCtx(ctx, mockBatchName)
		}},
		{"ExecuteBatchCASWithCtx", func(ctx context.Context, c *Client, d *mockDependencies) error {
			d.mockSession.EXPECT().executeBatchCAS(carriesCtxValue(), d.mockBatch).Return(true, nil)

			_, err := c.ExecuteBatchCASWithCtx(ctx, mockBatchName)

			return err
		}},
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			client, mockDeps := initTest(t)
			ctx := context.WithValue(t.Context(), ctxTestValueKey, "yes")

			require.NoError(t, tc.run(ctx, client, mockDeps))
			require.True(t, mockDeps.ctrl.Satisfied(), "the driver was not called with the caller's ctx")
		})
	}
}

// Test_ScyllaSession_QueryBindsContext asserts the wrapper binds ctx to the gocql query. Before the fix
// internal.go built the query with no WithContext, so Context() was context.Background() and the value
// was missing. A closed session is enough: no cluster is needed to build a query.
func Test_ScyllaSession_QueryBindsContext(t *testing.T) {
	ctx := context.WithValue(t.Context(), ctxTestValueKey, "yes")

	q, ok := closedGocqlSession().Query(ctx, "SELECT 1").(*scylladbQuery)

	require.True(t, ok)
	require.Equal(t, "yes", q.query.Context().Value(ctxTestValueKey))
}
