package storage

import (
	"errors"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/require"
)

func TestS3NotFoundClassification(t *testing.T) {
	require.True(t, isNotFoundError(fmt.Errorf("wrapped: %w", &types.NoSuchKey{})))
	require.True(t, isNotFoundError(&types.NotFound{}))
	require.False(t, isNotFoundError(errors.New("backend unavailable while checking NoSuchKey")))
	require.False(t, isNotFoundError(&types.NoSuchBucket{}))
}
