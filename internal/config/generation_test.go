package config

// A published config snapshot carries a Provider-assigned generation number:
// it is how the handler records prove one request used one snapshot. These
// tests pin the numbering rules and, most importantly, that a rejected reload
// never mints a new generation (the last-good snapshot and its number stay in
// place, so a request's audit generation keeps meaning "the config that
// actually decided it").

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProvider_StampsGenerationOnConstruction(t *testing.T) {
	// Every Provider publishes its config with a non-zero generation.
	static := NewStaticProvider(baseConfig(t))
	assert.NotZero(t, static.Get().Generation())

	reloadable := NewProvider(baseConfig(t), time.Minute, "json", func(context.Context) ([]byte, error) {
		return []byte(`{}`), nil
	})
	assert.NotZero(t, reloadable.Get().Generation())
}

func TestProvider_SuccessfulRefreshAdvancesGeneration(t *testing.T) {
	base := baseConfig(t)
	var calls atomic.Int32
	p := NewProvider(base, time.Minute, "yaml", func(context.Context) ([]byte, error) {
		n := calls.Add(1)
		if n == 1 {
			return []byte(`role_mappings:
  - subject: "owner/.*"
    roles: ["arn:aws:iam::123456789012:role/ci"]
`), nil
		}
		return []byte(`role_mappings:
  - subject: "owner/.*"
    roles: ["arn:aws:iam::123456789012:role/other"]
`), nil
	})

	first := p.Get().Generation()
	require.NoError(t, p.Refresh(context.Background()))
	second := p.Get().Generation()
	require.NoError(t, p.Refresh(context.Background()))
	third := p.Get().Generation()

	assert.Greater(t, second, first)
	assert.Greater(t, third, second)
}

func TestProvider_FailedRefreshKeepsGeneration(t *testing.T) {
	base := baseConfig(t)
	var fail atomic.Bool
	role := "ci"
	p := NewProvider(base, time.Minute, "yaml", func(context.Context) ([]byte, error) {
		if fail.Load() {
			return nil, errors.New("s3 unavailable")
		}
		return []byte(fmt.Sprintf(`role_mappings:
  - subject: "owner/.*"
    roles: ["arn:aws:iam::123456789012:role/%s"]
`, role)), nil
	})
	require.NoError(t, p.Refresh(context.Background()))
	goodGen := p.Get().Generation()

	fail.Store(true)
	require.Error(t, p.Refresh(context.Background()), "the failed fetch must surface an error")
	assert.Equal(t, goodGen, p.Get().Generation(), "a failed refresh never mints a generation")

	// A changed, valid overlay resumes the sequence (an identical payload would
	// take the unchanged-fast-path and need not republish).
	fail.Store(false)
	role = "recovered"
	require.NoError(t, p.Refresh(context.Background()))
	assert.Greater(t, p.Get().Generation(), goodGen, "the next successful refresh resumes the sequence")
}

func TestProvider_InvalidOverlayKeepsGeneration(t *testing.T) {
	base := baseConfig(t)
	var payload atomic.Pointer[[]byte]
	good := []byte(`role_mappings:
  - subject: "owner/.*"
    roles: ["arn:aws:iam::123456789012:role/ci"]
`)
	payload.Store(&good)
	p := NewProvider(base, time.Minute, "yaml", func(context.Context) ([]byte, error) {
		return *payload.Load(), nil
	})
	require.NoError(t, p.Refresh(context.Background()))
	goodSnap := p.Get()
	goodGen := goodSnap.Generation()

	// Universal subject pattern: rejected by Validate(), never published.
	broken := []byte(`role_mappings:
  - subject: ".*"
    roles: ["arn:aws:iam::123456789012:role/ci"]
`)
	payload.Store(&broken)
	require.Error(t, p.Refresh(context.Background()))
	assert.Equal(t, goodGen, p.Get().Generation(), "a rejected overlay never mints a generation")
	assert.Equal(t, goodSnap.RoleMappings, p.Get().RoleMappings, "the last-good mappings stay in place")
}

// A config built without a Provider has no generation; a request that somehow
// holds one must still behave, and the audit field omits zero anyway.
func TestConfig_GenerationDefaultsToZero(t *testing.T) {
	cfg := baseConfig(t)
	assert.Zero(t, cfg.Generation())
}

// The sequence on one Provider is strictly monotonic across publications.
func TestProvider_GenerationIsMonotonic(t *testing.T) {
	base := baseConfig(t)
	var n atomic.Int32
	p := NewProvider(base, time.Minute, "yaml", func(context.Context) ([]byte, error) {
		i := n.Add(1)
		return []byte(fmt.Sprintf(`role_mappings:
  - subject: "owner/.*"
    roles: ["arn:aws:iam::123456789012:role/r%d"]
`, i)), nil
	})
	prev := p.Get().Generation()
	for range 3 {
		require.NoError(t, p.Refresh(context.Background()))
		cur := p.Get().Generation()
		assert.Greater(t, cur, prev)
		prev = cur
	}
}
