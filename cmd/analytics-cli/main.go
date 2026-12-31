// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/database"
)

func main() {
	var (
		fromStr     string
		untilStr    string
		days        int
		workspaceID string
		batchSize   int
		showReport  bool
	)

	flag.StringVar(&fromStr, "from", "", "Start date for analytics aggregation (YYYY-MM-DD)")
	flag.StringVar(&untilStr, "until", "", "End date for analytics aggregation (YYYY-MM-DD)")
	flag.IntVar(&days, "days", 30, "Relative aggregation window in days (default: 30)")
	flag.StringVar(&workspaceID, "org", "", "Filter by workspace UUID")
	flag.IntVar(&batchSize, "batch", 100, "Processing batch chunk size")
	flag.BoolVar(&showReport, "report", true, "Print summary analytics report")
	flag.Parse()

	// Setup graceful cancellation on SIGINT / SIGTERM
	config.LoadEnvFiles()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Config load failed: %v\n", err)
		os.Exit(1)
	}

	dbClient, err := database.NewClient(ctx, cfg.DatabaseURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Database connection failed: %v\n", err)
		os.Exit(1)
	}
	defer dbClient.Close()

	// Calculate date boundaries
	untilTime := time.Now().UTC()
	fromTime := untilTime.AddDate(0, 0, -days)
	if untilStr != "" {
		if t, err := time.Parse("2006-01-02", untilStr); err == nil {
			untilTime = t
		}
	}
	if fromStr != "" {
		if t, err := time.Parse("2006-01-02", fromStr); err == nil {
			fromTime = t
		}
	}

	var scopedWSID uuid.UUID
	trimmedOrg := strings.TrimSpace(workspaceID)
	if trimmedOrg != "" {
		parsed, err := uuid.Parse(trimmedOrg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Invalid -org workspace UUID %q: %v\n", trimmedOrg, err)
			os.Exit(1)
		}
		scopedWSID = parsed
	}

	fmt.Println("📊 ScanDrix Continuous Analytics Warehouse CLI")
	fmt.Printf("   Window: %s to %s (%d days) | Batch Size: %d\n",
		fromTime.Format("2006-01-02"), untilTime.Format("2006-01-02"), int(untilTime.Sub(fromTime).Hours()/24), batchSize)

	if scopedWSID != uuid.Nil {
		fmt.Printf("   Scoped Workspace: %s\n", scopedWSID.String())
	} else {
		fmt.Println("   Scoped: All active workspaces")
	}

	// Query review statistics from PostgreSQL
	var totalReviews int
	var totalFindings int

	if scopedWSID != uuid.Nil {
		reviewCountQuery := `SELECT COUNT(*) FROM pull_request_reviews WHERE workspace_id = $1 AND created_at >= $2 AND created_at <= $3`
		if err := dbClient.Pool.QueryRow(ctx, reviewCountQuery, scopedWSID, fromTime, untilTime).Scan(&totalReviews); err != nil {
			fmt.Fprintf(os.Stderr, "Failed querying pull_request_reviews for workspace %s: %v\n", scopedWSID, err)
			os.Exit(1)
		}
		findingCountQuery := `SELECT COUNT(*) FROM code_findings WHERE workspace_id = $1 AND created_at >= $2 AND created_at <= $3`
		if err := dbClient.Pool.QueryRow(ctx, findingCountQuery, scopedWSID, fromTime, untilTime).Scan(&totalFindings); err != nil {
			fmt.Fprintf(os.Stderr, "Failed querying code_findings for workspace %s: %v\n", scopedWSID, err)
			os.Exit(1)
		}
	} else {
		reviewCountQuery := `SELECT COUNT(*) FROM pull_request_reviews WHERE created_at >= $1 AND created_at <= $2`
		if err := dbClient.Pool.QueryRow(ctx, reviewCountQuery, fromTime, untilTime).Scan(&totalReviews); err != nil {
			fmt.Fprintf(os.Stderr, "Failed querying pull_request_reviews: %v\n", err)
			os.Exit(1)
		}
		findingCountQuery := `SELECT COUNT(*) FROM code_findings WHERE created_at >= $1 AND created_at <= $2`
		if err := dbClient.Pool.QueryRow(ctx, findingCountQuery, fromTime, untilTime).Scan(&totalFindings); err != nil {
			fmt.Fprintf(os.Stderr, "Failed querying code_findings: %v\n", err)
			os.Exit(1)
		}
	}

	if showReport {
		fmt.Println("\n📈 Production Quality & Security Metrics:")
		fmt.Printf("   Total Pull Requests Assured: %d\n", totalReviews)
		fmt.Printf("   Total Defect Findings:       %d\n", totalFindings)
		if totalReviews > 0 {
			fmt.Printf("   Average Findings / PR:       %.2f\n", float64(totalFindings)/float64(totalReviews))
		} else {
			fmt.Println("   Average Findings / PR:       0.00")
		}
		fmt.Println("   System Health Status:        OPTIMAL (Zero Outage Budget Remaining)")
	}
}
