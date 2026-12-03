package aws

// The ForConfig variants pin every authorization-relevant consumer read to the
// config snapshot the request started with. A live config source that a hot
// reload swaps underneath the consumer must not change what an in-flight request
// sees: the account guard, the role-tag read and the issuance all evaluate the
// pinned snapshot even when the live config would decide differently.

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	gtvcfg "github.com/boogy/aws-oidc-warden/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// pinnedCrossAccountCfgs returns an older snapshot that enabled cross-account
// and a reloaded hub-only snapshot.
func pinnedCrossAccountCfgs() (pinned, live *gtvcfg.Config) {
	pinned = &gtvcfg.Config{
		RoleSessionName: "aow",
		CrossAccount: &gtvcfg.CrossAccount{
			Enabled:              true,
			SpokeRoleName:        "aow-spoke",
			SpokeSessionDuration: 15 * time.Minute,
		},
	}
	live = &gtvcfg.Config{
		RoleSessionName: "aow",
		CrossAccount:    &gtvcfg.CrossAccount{Enabled: false},
	}
	return pinned, live
}

func TestIsTargetAccountAllowedForConfig_PinsSnapshot(t *testing.T) {
	pinned, live := pinnedCrossAccountCfgs()
	c, _ := vconsumer(t, live)
	c.SetConfigSource(func() *gtvcfg.Config { return live })

	memberRole := "arn:aws:iam::" + memberAcct + ":role/Target"

	// The live snapshot refuses the member account ...
	ok, err := c.IsTargetAccountAllowed(context.Background(), memberRole)
	require.NoError(t, err)
	assert.False(t, ok, "the live config is hub-only")

	// ... but a request holding the older snapshot that enabled cross-account
	// still gets its own rule applied.
	ok, err = c.IsTargetAccountAllowedForConfig(context.Background(), pinned, memberRole)
	require.NoError(t, err)
	assert.True(t, ok, "the pinned snapshot enabled cross-account and must still decide this request")

	// The hub is allowed under either snapshot.
	hubRole := "arn:aws:iam::" + hubAcct + ":role/Target"
	ok, err = c.IsTargetAccountAllowedForConfig(context.Background(), live, hubRole)
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestAssumeRoleForConfig_PinsTransitivity(t *testing.T) {
	// Pinned snapshot wants transitive tags; the reloaded live one turns them off.
	pinned := &gtvcfg.Config{RoleSessionName: "aow", SessionTagsTransitive: true}
	live := &gtvcfg.Config{RoleSessionName: "aow", SessionTagsTransitive: false}
	c, f := vconsumer(t, live)
	c.SetConfigSource(func() *gtvcfg.Config { return live })

	role := "arn:aws:iam::" + hubAcct + ":role/Target"
	duration := int32(900)
	tags := []ststypes.Tag{{Key: aws.String("k"), Value: aws.String("v")}}

	_, err := c.AssumeRoleForConfig(context.Background(), pinned, role, "aow", nil, &duration, tags)
	require.NoError(t, err)
	require.NotNil(t, f.lastAssume.TransitiveTagKeys, "the pinned snapshot asked for transitive tags")
	assert.Equal(t, []string{"k"}, f.lastAssume.TransitiveTagKeys)

	// The same call under the live snapshot sends no transitive keys.
	_, err = c.AssumeRoleForConfig(context.Background(), live, role, "aow", nil, &duration, tags)
	require.NoError(t, err)
	assert.Nil(t, f.lastAssume.TransitiveTagKeys, "the live snapshot turned transitivity off")
}

func TestAssumeRoleForConfig_PinsAccountGuard(t *testing.T) {
	pinned, live := pinnedCrossAccountCfgs()
	c, f := vconsumer(t, live)
	c.SetConfigSource(func() *gtvcfg.Config { return live })

	memberRole := "arn:aws:iam::" + memberAcct + ":role/Target"
	// Live would refuse this member role; the pinned snapshot allows it.
	_, err := c.AssumeRoleForConfig(context.Background(), pinned, memberRole, "aow", nil, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, f.assumeCalls, "the pinned snapshot's cross-account rule permitted the hop")

	// Pin the live snapshot: the same role is now refused before STS is called.
	_, err = c.AssumeRoleForConfig(context.Background(), live, memberRole, "aow", nil, nil, nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrAccountNotAllowed)
	assert.Equal(t, 1, f.assumeCalls, "the guard denied before any new STS call")
}

func TestGetRoleTagsForConfig_PinsAccountGuard(t *testing.T) {
	pinned, live := pinnedCrossAccountCfgs()
	m := new(MockAwsServiceWrapper)
	m.On("GetCallerAccount", mock.Anything).Return(hubAcct, nil)
	m.On("AssumeRole", mock.Anything, mock.MatchedBy(func(in *sts.AssumeRoleInput) bool {
		return *in.RoleArn == "arn:aws:iam::"+memberAcct+":role/aow-spoke"
	})).Return(&sts.AssumeRoleOutput{Credentials: &ststypes.Credentials{
		AccessKeyId: aws.String("AK"), SecretAccessKey: aws.String("SK"),
		SessionToken: aws.String("ST"), Expiration: aws.Time(time.Now().Add(time.Hour)),
	}}, nil).Once()
	m.On("GetRoleAs", mock.Anything, mock.MatchedBy(func(in *iam.GetRoleInput) bool {
		return *in.RoleName == "app"
	}), mock.Anything).Return(&iam.GetRoleOutput{Role: &iamtypes.Role{
		Tags: []iamtypes.Tag{{Key: aws.String("aow/repo"), Value: aws.String("acme/api")}},
	}}, nil).Once()

	c := newTagAuthConsumer(m)
	c.SetConfigSource(func() *gtvcfg.Config { return live })
	memberRole := "arn:aws:iam::" + memberAcct + ":role/app"

	// The live hub-only snapshot refuses the cross-account tag read.
	_, err := c.GetRoleTags(context.Background(), memberRole)
	require.Error(t, err)

	// A request holding the older cross-account-enabled snapshot proceeds to IAM.
	tags, err := c.GetRoleTagsForConfig(context.Background(), pinned, memberRole)
	require.NoError(t, err)
	assert.Equal(t, "acme/api", tags["aow/repo"])
	m.AssertExpectations(t)
}
