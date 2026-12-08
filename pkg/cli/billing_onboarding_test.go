package cli

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/fogpipe/cloud-cli/pkg/client"
)

// Each state of an onboarding says what is next, and who does it.
func TestOnboardingWords(t *testing.T) {
	at := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	assert.Equal(t, "This organization is not invoiced: there is nothing to onboard.",
		onboardingWords(&client.Onboarding{}))
	assert.Equal(t, "Onboarded on 8 December 2026, under the terms of 2026-11-20.",
		onboardingWords(&client.Onboarding{Required: true, Details: true, OnboardedAt: &at, OnboardedTerms: "2026-11-20"}))
	assert.Contains(t, onboardingWords(&client.Onboarding{Required: true, TermsVersion: "2026-11-20"}),
		"fpcloud billing details set")
	assert.Equal(t, "Not onboarded. The invoice details are set. Next: an owner accepts the terms of 2026-11-20 in the console.",
		onboardingWords(&client.Onboarding{Required: true, Details: true, TermsVersion: "2026-11-20"}))
}
