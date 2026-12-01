package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/operations"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/embed"
)

type embeddingBackstopBudget struct {
	deadline   time.Time
	generation vector.GenerationID
}

func embeddingBackstopBudgetFromFlags(cmd *cobra.Command) (*embeddingBackstopBudget, error) {
	flags := cmd.Flags()
	hasDeadline := flags.Changed("pause-at")
	hasGeneration := flags.Changed("expect-active-generation")
	if !hasDeadline && !hasGeneration {
		return nil, nil
	}
	if !hasDeadline || !hasGeneration || !embedBackstop || embedFullRebuild ||
		len(embedAccounts) != 0 || len(embedCollections) != 0 {
		return nil, errors.New("--pause-at and --expect-active-generation require an unoverridden --backstop without --full-rebuild")
	}
	raw, err := flags.GetString("pause-at")
	if err != nil {
		return nil, err
	}
	deadline, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return nil, errors.New("--pause-at must be an RFC3339 timestamp")
	}
	generation, err := flags.GetInt64("expect-active-generation")
	if err != nil || generation <= 0 {
		return nil, errors.New("--expect-active-generation must be a positive integer")
	}
	// Anchor the supplied wall-clock deadline to this process's monotonic
	// clock. Gate/setup time counts toward the external watchdog budget.
	now := time.Now()
	return &embeddingBackstopBudget{deadline: now.Add(deadline.Sub(now)), generation: vector.GenerationID(generation)}, nil
}

func runBudgetedEmbeddingBackstop(ctx context.Context, runner scheduler.EmbedRunner, budget *embeddingBackstopBudget, out io.Writer) error {
	due := func() bool { return !time.Now().Before(budget.deadline) }
	if due() {
		return errors.New("embedding backstop budget elapsed before work could start")
	}
	ctx = embed.WithBackstopPause(ctx, due)
	gen := budget.generation
	scope := operations.PassScope{
		Key:     fmt.Sprintf("cli:%s:g:%d:backstop", uuid.NewString(), gen),
		Trigger: operations.TriggerManual, StartedAt: time.Now().UTC(),
	}
	res, err := runner.RunBackstop(ctx, gen, scope)
	if err = errors.Join(err, ctx.Err()); err != nil {
		return fmt.Errorf("budgeted embedding backstop: %w", err)
	}
	if res.Failed != 0 {
		return fmt.Errorf("budgeted embedding backstop reported %d failed messages or people", res.Failed)
	}
	if !res.PausedForBudget && !res.ScanComplete {
		return errors.New("embedding backstop returned without completing the scan or acknowledging a budget pause")
	}
	if res.PausedForBudget && res.Succeeded <= 0 {
		return errors.New("embedding backstop reached its pause boundary without committing any embeddings")
	}
	if _, err := fmt.Fprintf(out, "Scanned: %d, succeeded: %d, failed: %d, truncated: %d\n",
		res.Claimed, res.Succeeded, res.Failed, res.Truncated); err != nil {
		return err
	}
	outcome := "completed"
	if res.PausedForBudget {
		outcome = "paused"
	}
	_, err = fmt.Fprintf(out, "\nEmbedding backstop terminal: outcome=%s generation=%d committed=%d\n", outcome, gen, res.Succeeded)
	return err
}
