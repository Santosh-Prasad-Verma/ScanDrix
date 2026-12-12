package database_test

import (
	"fmt"
	"strings"
)

// formatVec serializes a float32 slice into a PostgreSQL vector literal string format: "[0.1, 0.2, ...]".
func formatVec(v []float32) string {
	var sb strings.Builder
	sb.WriteByte('[')
	for i, f := range v {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(fmt.Sprintf("%f", f))
	}
	sb.WriteByte(']')
	return sb.String()
}
