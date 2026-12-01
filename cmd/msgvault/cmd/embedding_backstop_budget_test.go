//go:build sqlite_vec

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/operations"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/embed"
)

func TestBudgetedEmbeddingBuildKeepsGenerationAndBindsReceipt(t *testing.T) {
	embedded := 0
	provider := fakeEmbeddingsServer(t, &embedded, 768)
	dir := t.TempDir()
	seedTwoAccountMainDB(t, dir)
	cfg := config.NewDefaultConfig()
	cfg.HomeDir, cfg.Data.DataDir = dir, dir
	cfg.Vector.Enabled = true
	cfg.Vector.DBPath = filepath.Join(dir, "vectors.db")
	cfg.Vector.Embeddings.Endpoint = provider.URL
	cfg.Vector.Embeddings.Model = "nomic-embed-text"
	cfg.Vector.Embeddings.Dimension = 768
	oldRebuild, oldYes, oldBackstop := embedFullRebuild, embedYes, embedBackstop
	oldAccounts, oldCollections := embedAccounts, embedCollections
	t.Cleanup(func() {
		embedFullRebuild, embedYes, embedBackstop = oldRebuild, oldYes, oldBackstop
		embedAccounts, embedCollections = oldAccounts, oldCollections
	})
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	initial := &cobra.Command{}
	initial.SetContext(ctx)
	initial.SetOut(io.Discard)
	initial.SetErr(io.Discard)
	embedFullRebuild, embedYes, embedBackstop = true, true, false
	embedAccounts, embedCollections = nil, nil
	require.NoError(t, runEmbeddingsBuildLocal(initial))
	require.Equal(t, 2, embedded)
	stamp := embedGenByID(t, dir)[1]
	require.True(t, stamp.Valid)
	gen := stamp.Int64
	require.Positive(t, gen)

	run := func(g int64, deadline time.Time, extra ...string) (string, error) {
		var stdout bytes.Buffer
		command := newEmbeddingsBuildCmd("build")
		command.SetContext(ctx)
		command.SetOut(&stdout)
		command.SetErr(io.Discard)
		args := []string{"--backstop", "--pause-at", deadline.Format(time.RFC3339Nano),
			"--expect-active-generation", fmt.Sprint(g)}
		require.NoError(t, command.ParseFlags(append(args, extra...)))
		err := runEmbeddingsBuildLocal(command)
		return stdout.String(), err
	}
	deadline := time.Now().Add(5 * time.Minute)
	out, err := run(gen, deadline)
	require.NoError(t, err)
	assert.Contains(t, out, fmt.Sprintf("Embedding backstop terminal: outcome=completed generation=%d committed=0", gen))
	out, err = run(gen+1, deadline)
	require.ErrorContains(t, err, "expected active generation")
	assert.NotContains(t, out, "Embedding backstop terminal")
	out, err = run(gen, time.Now().Add(-time.Minute))
	require.ErrorContains(t, err, "budget elapsed before work could start")
	assert.NotContains(t, out, "Embedding backstop terminal")
	out, err = run(gen, deadline, "--full-rebuild")
	require.ErrorContains(t, err, "without --full-rebuild")
	assert.NotContains(t, out, "Embedding backstop terminal")
	assert.Equal(t, 2, embedded, "budgeted no-work checks did not embed or replace anything")
	assert.Equal(t, stamp, embedGenByID(t, dir)[1])
}

type budgetProofRunner struct {
	scheduler.EmbedRunner
	result embed.RunResult
	err    error
}

func (r budgetProofRunner) RunBackstop(context.Context, vector.GenerationID, operations.PassScope) (embed.RunResult, error) {
	return r.result, r.err
}

func TestBudgetedEmbeddingReceiptRequiresProof(t *testing.T) {
	for _, tc := range []struct {
		name      string
		res       embed.RunResult
		workerErr error
		want      string
	}{
		{name: "committed progress", res: embed.RunResult{Claimed: 2, Succeeded: 2, PausedForBudget: true}},
		{name: "no progress", res: embed.RunResult{PausedForBudget: true}, want: "without committing any embeddings"},
		{name: "real failures even with progress", res: embed.RunResult{Succeeded: 2, Failed: 1, PausedForBudget: true}, want: "reported 1 failed"},
		{name: "unrecorded pause", res: embed.RunResult{Succeeded: 2, PausedForBudget: true}, workerErr: errors.New("receipt write failed"), want: "receipt write failed"},
		{name: "unknown incomplete exit", res: embed.RunResult{Succeeded: 2}, want: "without completing the scan or acknowledging a budget pause"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			budget := &embeddingBackstopBudget{deadline: time.Now().Add(time.Minute), generation: 7}
			err := runBudgetedEmbeddingBackstop(t.Context(), budgetProofRunner{result: tc.res, err: tc.workerErr}, budget, &out)
			if tc.want == "" {
				require.NoError(t, err)
				assert.Contains(t, out.String(), "Embedding backstop terminal: outcome=paused generation=7 committed=2")
			} else {
				require.ErrorContains(t, err, tc.want)
				assert.NotContains(t, out.String(), "Embedding backstop terminal")
			}
		})
	}
}

func TestBudgetedEmbeddingDeadlineAndReceiptCrossDaemonHTTP(t *testing.T) {
	oldRebuild, oldYes, oldBackstop := embedFullRebuild, embedYes, embedBackstop
	oldAccounts, oldCollections := embedAccounts, embedCollections
	t.Cleanup(func() {
		embedFullRebuild, embedYes, embedBackstop = oldRebuild, oldYes, oldBackstop
		embedAccounts, embedCollections = oldAccounts, oldCollections
	})
	stamp := time.Now().UTC().Add(time.Minute).Format(time.RFC3339)
	const receipt = "Embedding backstop terminal: outcome=paused generation=7 committed=2"
	server, requests := newDaemonCLIRunnerTestServer(t, func(req daemonCLIRunTestRequest) {
		assert.Equal(t, []string{"embeddings", "build", "--backstop", "--expect-active-generation=7", "--pause-at=" + stamp}, req.Args)
	}, fmt.Sprintf(`{"type":"stdout","data":%q}`, receipt+"\n"), `{"type":"complete"}`)
	cfg := testConfigValue()
	ctx := configureRemoteDaemonForTest(t, server.URL, cfg)
	root := &cobra.Command{Use: daemonService}
	root.SetContext(ctx)
	group := &cobra.Command{Use: embeddingsCommandName}
	group.AddCommand(newEmbeddingsBuildCmd("build"))
	root.AddCommand(group)
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"embeddings", "build", "--backstop", "--pause-at", stamp, "--expect-active-generation", "7"})
	require.NoError(t, root.Execute())
	assert.Equal(t, receipt+"\n", out.String())
	assert.EqualValues(t, 1, requests.Load())
}
