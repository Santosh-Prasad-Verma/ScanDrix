package contracts

import (
	"os"
	"strings"
)

// IsProductionLikeEnv returns true when any deployment environment variable
// indicates a production or staging runtime where security fallbacks are prohibited.
func IsProductionLikeEnv() bool {
	candidates := []string{
		strings.ToLower(strings.TrimSpace(os.Getenv("APP_ENV"))),
		strings.ToLower(strings.TrimSpace(os.Getenv("ENVIRONMENT"))),
		strings.ToLower(strings.TrimSpace(os.Getenv("SCANDRIX_ENV"))),
		strings.ToLower(strings.TrimSpace(os.Getenv("GO_ENV"))),
	}
	for _, c := range candidates {
		switch c {
		case "production", "prod", "staging", "stage":
			return true
		}
	}
	return false
}
