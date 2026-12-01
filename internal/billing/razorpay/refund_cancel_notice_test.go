package razorpay

import (
	"testing"

	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
)

func TestFormatRefundAmountUsesTransactionAndCurrency(t *testing.T) {
	txINR := &models.BillingTransaction{Amount: 249900, Currency: "INR"}
	assert.Equal(t, "₹2499.00 INR", formatRefundAmount(249900, txINR, ""))

	txUSD := &models.BillingTransaction{Amount: 4900, Currency: "USD"}
	assert.Equal(t, "$49.00 USD", formatRefundAmount(0, txUSD, ""))

	assert.Equal(t, "Full payment refund", formatRefundAmount(0, nil, "INR"))
}
