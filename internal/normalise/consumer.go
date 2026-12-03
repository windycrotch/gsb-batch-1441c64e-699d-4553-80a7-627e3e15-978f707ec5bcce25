// Package normalise implements the data normalisation and storage service (Team 7).
// Consumes `jobs.raw` topic, uses LLM-assisted field mapping,
// deduplicates, and writes canonical job records to Postgres.
package normalise

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/careerscout/careerscout/internal/queue"
	"go.uber.org/zap"
)

// RawJobEnvelope is the message schema on the jobs.raw topic.
// SourceEndpoint is the data_sources.endpoint_url the payload was
// captured from; it is required so every job can be attributed to a
// registered source before it is written.
type RawJobEnvelope struct {
	Domain         string          `json:"domain"`
	CompanyID      string          `json:"company_id"`
	SourceEndpoint string          `json:"source_endpoint"`
	RawJSON        json.RawMessage `json:"raw_json"`
	CapturedAt     time.Time       `json:"captured_at"`
}

// Consumer reads from the jobs.raw Redpanda topic and dispatches each
// envelope to the normaliser pipeline.
type Consumer struct {
	consumer   *queue.Consumer
	normaliser *Normaliser
	writer     *Writer
	log        *zap.Logger
}

// NewConsumer creates a new jobs.raw consumer.
func NewConsumer(consumer *queue.Consumer, n *Normaliser, w *Writer, log *zap.Logger) *Consumer {
	return &Consumer{consumer: consumer, normaliser: n, writer: w, log: log}
}

// Run starts the consume loop. Blocks until ctx is cancelled.
func (c *Consumer) Run(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return nil
		}

		pollCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := c.consumer.Poll(pollCtx, func(_, _ string, value []byte) error {
			return c.process(ctx, value)
		})
		cancel()

		if err != nil && ctx.Err() == nil {
			c.log.Warn("normalise: poll error", zap.Error(err))
			time.Sleep(1 * time.Second)
		}
	}
}

func (c *Consumer) process(ctx context.Context, value []byte) error {
	var envelope RawJobEnvelope
	if err := json.Unmarshal(value, &envelope); err != nil {
		return fmt.Errorf("normalise: unmarshal envelope: %w", err)
	}

	// The envelope must name its source endpoint; without it no job can
	// be attributed to a data_sources row. Fail the message so it stays
	// uncommitted and redeliverable rather than writing source-less jobs.
	if envelope.SourceEndpoint == "" {
		return fmt.Errorf("normalise: envelope for domain %q has no source_endpoint", envelope.Domain)
	}

	// Normalise the raw JSON into canonical job records. Records that
	// cannot be mapped are skipped (and logged) inside Normalise — they
	// never reach the writer and don't affect the rest of the batch.
	jobs, err := c.normaliser.Normalise(ctx, envelope)
	if err != nil {
		c.log.Warn("normalise failed",
			zap.String("domain", envelope.Domain),
			zap.Error(err),
		)
		return nil // don't retry normalisation failures — they require human review
	}

	// Persist the batch atomically. Any failure (unknown source endpoint,
	// DB error) aborts the whole batch and fails the message so it is
	// redelivered; a redelivered message converges to the same rows
	// because upserts key on (source_id, external_id) and seenAt comes
	// from the envelope's capture timestamp.
	seenAt := envelope.CapturedAt
	if seenAt.IsZero() {
		seenAt = time.Now()
	}
	if err := c.writer.Write(ctx, envelope.SourceEndpoint, jobs, seenAt); err != nil {
		return fmt.Errorf("normalise: write jobs: %w", err)
	}

	c.log.Info("normalised and stored jobs",
		zap.String("domain", envelope.Domain),
		zap.String("source_endpoint", envelope.SourceEndpoint),
		zap.Int("job_count", len(jobs)),
	)
	return nil
}
