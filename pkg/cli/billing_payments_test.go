package cli

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/fogpipe/cloud-cli/pkg/client"
)

// A payment says what it was for and how it ended: a card added, an invoice
// paid, one still in flight with where to finish it, and one that did not go
// through with the provider's reason and that nothing was charged.
func TestAPaymentSaysWhatItWasForAndHowItEnded(t *testing.T) {
	assert.Equal(t, "Adding a card went through: the card is on file. Test mode: no money moves.",
		paymentWords(&client.BillingPayment{Purpose: "setup", Status: "paid", Mode: "test", Amount: "0.00", Currency: "EUR"}))
	assert.Equal(t, "Paying invoice inv-1, 46.50 EUR, went through.",
		paymentWords(&client.BillingPayment{Purpose: "pay_now", Status: "paid", Mode: "live", InvoiceID: "inv-1", Amount: "46.50", Currency: "EUR"}))
	assert.Equal(t, "Paying invoice inv-1, 46.50 EUR, is still in progress (open). Complete it at https://pay.example/x",
		paymentWords(&client.BillingPayment{Purpose: "pay_now", Status: "open", Mode: "live", InvoiceID: "inv-1", Amount: "46.50", Currency: "EUR", CheckoutURL: "https://pay.example/x"}))
	assert.Equal(t, "Paying invoice inv-1, 46.50 EUR, did not go through (failed: insufficient_funds). Nothing was charged.",
		paymentWords(&client.BillingPayment{Purpose: "pay_now", Status: "failed", Mode: "live", InvoiceID: "inv-1", Amount: "46.50", Currency: "EUR", FailureReason: "insufficient_funds"}))
}
