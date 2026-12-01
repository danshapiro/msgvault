//go:build sqlite_vec

package embed

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/operations"
	"go.kenn.io/msgvault/internal/testutil"
)

type budgetBoundaryClient struct {
	EmbeddingClient
	atBatch func(context.Context)
}

func (c budgetBoundaryClient) Embed(ctx context.Context, inputs []string) ([][]float32, error) {
	c.atBatch(ctx)
	return c.EmbeddingClient.Embed(ctx, inputs)
}

func TestBackstopBudgetCommitsAndResumes(t *testing.T) {
	f := newWorkerFixture(t, 5)
	recorder := testutil.NewTestStore(t)
	due := false
	w := NewWorker(WorkerDeps{
		Backend: f.Backend, VectorsDB: f.VectorsDB, MainDB: f.MainDB,
		Store: f.Store, BatchSize: 2, Recorder: recorder,
		Client: budgetBoundaryClient{EmbeddingClient: f.FakeClient, atBatch: func(ctx context.Context) {
			due = true
			require.NoError(t, ctx.Err(), "the budget is a boundary check, not an in-flight cancellation")
		}},
	})
	scope := testEmbeddingPassScope()
	ctx := WithBackstopPause(t.Context(), func() bool { return due })
	res, err := w.RunBackstop(ctx, f.BuildingGen, scope)
	require.NoError(t, err)
	assert.Equal(t, RunResult{Claimed: 2, Succeeded: 2, PausedForBudget: true}, res)
	assert.Equal(t, 1, f.FakeClient.calls)
	assert.Equal(t, 3, countMissing(t, f.MainDB, int64(f.BuildingGen)))
	runs := messageEmbeddingOperationRuns(t, recorder)
	require.Len(t, runs, 1)
	assert.Equal(t, operations.StateSucceeded, runs[0].State)
	assert.EqualValues(t, 2, operationCounter(runs[0], operations.CounterSucceeded))
	assert.Zero(t, operationCounter(runs[0], operations.CounterFailed))

	// A different invocation uses the normal backstop and picks up only the
	// three uncommitted messages (including any below a forward watermark).
	res, err = newTestWorker(f, 2).RunBackstop(t.Context(), f.BuildingGen, testEmbeddingPassScope())
	require.NoError(t, err)
	assert.Equal(t, RunResult{Claimed: 3, Succeeded: 3, ScanComplete: true}, res)
	assert.Zero(t, countMissing(t, f.MainDB, int64(f.BuildingGen)))
}

func TestBackstopBudgetKeepsRealFailure(t *testing.T) {
	f := newWorkerFixture(t, 2)
	f.FakeClient.FailNext(100)
	ctx := WithBackstopPause(t.Context(), func() bool { return f.FakeClient.calls > 0 })
	res, err := newTestWorker(f, 1).RunBackstop(ctx, f.BuildingGen, testEmbeddingPassScope())
	require.ErrorContains(t, err, "embedding failure still unresolved at budget boundary")
	assert.False(t, res.PausedForBudget)
	assert.Positive(t, res.Failed)
	assert.Equal(t, 2, countMissing(t, f.MainDB, int64(f.BuildingGen)))
}

func TestBackstopBudgetDoesNotOverrideExternalCancellation(t *testing.T) {
	f := newWorkerFixture(t, 2)
	ctx, cancel := context.WithCancel(t.Context())
	ctx = WithBackstopPause(ctx, func() bool { return true })
	cancel()
	res, err := newTestWorker(f, 1).RunBackstop(ctx, f.BuildingGen, testEmbeddingPassScope())
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, res.PausedForBudget)
	assert.Zero(t, f.FakeClient.calls)
}

type backstopFailFinalReceipt struct{ operations.Recorder }

func (backstopFailFinalReceipt) Finish(context.Context, operations.StableID, operations.InvocationCounters, operations.State, *operations.PublicError) error {
	return errors.New("receipt write failed")
}

func TestBackstopBudgetFailsIfTerminalReceiptDoesNotPersist(t *testing.T) {
	f := newWorkerFixture(t, 2)
	due := false
	w := NewWorker(WorkerDeps{
		Backend: f.Backend, VectorsDB: f.VectorsDB, MainDB: f.MainDB,
		Store: f.Store, Client: f.FakeClient, BatchSize: 1,
		Recorder: backstopFailFinalReceipt{f.Recorder},
		Progress: func(ProgressReport) { due = true },
	})
	res, err := w.RunBackstop(WithBackstopPause(t.Context(), func() bool { return due }), f.BuildingGen, testEmbeddingPassScope())
	require.ErrorContains(t, err, "record budgeted backstop: receipt write failed")
	assert.True(t, res.PausedForBudget, "worker did stop; the error must prevent a successful acknowledgement")
	assert.Equal(t, 1, countMissing(t, f.MainDB, int64(f.BuildingGen)))
}
