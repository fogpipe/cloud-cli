package cli

import (
	"testing"
	"time"

	"github.com/fogpipe/cloud-cli/pkg/client"
	"github.com/stretchr/testify/assert"
)

// An organization's status says since when it is suspended and, once it has
// been told it will be deleted, the day it is deleted after.
func TestOrgStatusNamesTheSuspensionAndTheDeletionDay(t *testing.T) {
	since := time.Date(2026, 12, 9, 22, 0, 0, 0, time.UTC)
	after := time.Date(2027, 1, 8, 22, 0, 0, 0, time.UTC)
	assert.Equal(t, "active", orgStatus(&client.Organization{}))
	assert.Equal(t, "suspended since 2026-12-09", orgStatus(&client.Organization{SuspendedAt: &since}))
	assert.Equal(t, "suspended since 2026-12-09, deleted after 2027-01-08", orgStatus(&client.Organization{SuspendedAt: &since, DeletesAfter: &after}))
	assert.Equal(t, "active, deleted after 2027-01-08", orgStatus(&client.Organization{DeletesAfter: &after}))
}
