package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/scandrix/backend/internal/billing/invoicepdf"
	"github.com/scandrix/backend/internal/notifications/templates"
)

func main() {
	_ = os.Setenv("EXPORT_LOCAL_PREVIEWS", "true")
	repoRoot := "."
	if _, err := os.Stat("email_previews"); os.IsNotExist(err) {
		if _, err := os.Stat("../email_previews"); err == nil {
			repoRoot = ".."
		}
	}
	outDirs := []string{
		filepath.Join(repoRoot, "email_previews"),
	}

	for _, dir := range outDirs {
		if err := os.MkdirAll(dir, 0755); err != nil {
			panic(err)
		}
	}

	now := time.Now().UTC()
	sampleInvoice := templates.InvoiceDetails{
		InvoiceNumber:      "INV-2026-0042",
		RecipientName:      "Alex Rivera",
		RecipientEmail:     "alex@acmecorp.dev",
		OrganizationName:   "Acme Engineering",
		PlanTier:           "TEAM",
		BillingInterval:    "monthly",
		ItemDescription:    "ScanDrix Teams Plan (monthly)",
		Quantity:           3,
		UnitPriceFormatted: "₹720.34 INR",
		AmountFormatted:    "₹2,550.00 INR",
		AmountSubtotal:     "₹2,161.02 INR",
		TaxAmount:          "₹388.98 INR",
		TaxRatePercent:     18,
		OrderID:            "ord_99881122",
		PaymentID:          "pay_77334411",
		PaymentProvider:    "Razorpay",
		PaymentMethod:      "UPI / NetBanking / Cards",
		BillingDate:        now,
		NextBillingDate:    now.AddDate(0, 1, 0),
		BillingPortalURL:   "https://app.scandrix.dev/settings/subscription?invoice=ord_99881122",
	}

	samplePDFBytes, err := invoicepdf.Render(invoicepdf.Data{
		InvoiceNumber:   sampleInvoice.InvoiceNumber,
		IssuedAt:        sampleInvoice.BillingDate,
		BilledToName:    sampleInvoice.OrganizationName,
		BilledToDetails: []string{sampleInvoice.RecipientName, sampleInvoice.RecipientEmail},
		Items: []invoicepdf.LineItem{{
			Description: sampleInvoice.ItemDescription,
			Qty:         "3",
			UnitPrice:   invoicepdf.FormatAmount(720.34, "INR"),
			Total:       invoicepdf.FormatAmount(2161.02, "INR"),
		}},
		Subtotal:          invoicepdf.FormatAmount(2161.02, "INR"),
		TaxLabel:          "TAX (18% GST)",
		TaxAmount:         invoicepdf.FormatAmount(388.98, "INR"),
		GrandTotal:        invoicepdf.FormatAmount(2550.00, "INR"),
		PaymentProvider:   sampleInvoice.PaymentProvider,
		PaymentMethod:     sampleInvoice.PaymentMethod,
		PaymentID:         sampleInvoice.PaymentID,
		OrderID:           sampleInvoice.OrderID,
		Status:            "paid",
		BillingPeriodText: fmt.Sprintf("Period: %s - %s", now.Format("Jan 2, 2006"), now.AddDate(0, 1, 0).Format("Jan 2, 2006")),
	})
	if err != nil {
		panic(err)
	}

	type emailItem struct {
		id       string
		category string
		name     string
		subject  string
		html     string
	}

	emails := []emailItem{}

	// --- 1. Security & Authentication ---
	sReset, hReset := templates.RenderPasswordResetWithDetails(templates.PasswordResetDetails{
		RecipientName:  "Alex Rivera",
		ResetURL:       "https://scandrix.dev/reset-password?token=pwd_reset_live_tok_9918",
		Device:         "macOS 15.3 (Sequoia) · Chrome 124.0",
		IPAddress:      "198.51.100.42",
		Location:       "San Francisco, CA, United States",
		RequestedAt:    time.Now(),
		LockAccountURL: "https://scandrix.dev/account/lock?token=sec_lock_session_881",
	})
	emails = append(emails, emailItem{"password_reset", "Security & Auth", "Password Reset (15m Expiry)", sReset, hReset})

	sLogin, hLogin := templates.RenderNewDeviceLogin(templates.NewDeviceLoginDetails{
		RecipientName:  "Alex Rivera",
		Device:         "Linux x86_64 · Firefox 131.0",
		IPAddress:      "194.26.29.112",
		Location:       "Frankfurt am Main, Germany",
		LoginTime:      time.Now(),
		LockAccountURL: "https://scandrix.dev/account/lock?token=sec_lock_device_7721",
		ActivityURL:    "https://scandrix.dev/cockpit/security",
	})
	emails = append(emails, emailItem{"new_device_login", "Security & Auth", "New Device / Location Login", sLogin, hLogin})

	sAPIKey, hAPIKey := templates.RenderTeamAPIKeyCreated(templates.TeamAPIKeyCreatedDetails{
		RecipientName: "Alex Rivera",
		OrgName:       "Acme Engineering",
		KeyName:       "github-actions-ci-pipeline",
		KeyPrefix:     "scandrix_live_9f82...3e71",
		CreatedBy:     "Alex Rivera (alex@acme.dev)",
		Scopes:        []string{"ci:scan", "pr:review", "rules:read"},
		CreatedAt:     time.Now(),
		ManageKeysURL: "https://scandrix.dev/cockpit/settings/api-keys",
	})
	emails = append(emails, emailItem{"api_key_created", "Security & Auth", "Team API Key Created", sAPIKey, hAPIKey})

	sVerify, hVerify := templates.RenderEmailVerification("Alex Rivera", "https://scandrix.dev/confirm-email?token=sec_preview_demo_token_12345")
	emails = append(emails, emailItem{"email_verification", "Security & Auth", "Email Verification", sVerify, hVerify})

	// --- 2. Developer Workflow & Code Review ---
	sVuln, hVuln := templates.RenderCriticalVulnerabilityAlert(templates.CriticalVulnerabilityAlertDetails{
		RecipientName: "Alex Rivera",
		OrgName:       "Acme Engineering",
		Repository:    "acme/auth-service",
		BranchOrPR:    "PR #142 (fix/auth-tokens)",
		Severity:      "CRITICAL",
		FindingTitle:  "CWE-89: SQL Injection Vulnerability in User Query",
		RuleID:        "scandrix-sec-sql-004",
		FilePath:      "internal/db/users.go",
		LineNumber:    74,
		Description:   "Unsanitized user-supplied identifier is directly concatenated into a raw database query string, allowing arbitrary SQL execution.",
		Remediation:   "Replace raw string formatting with parameterized query placeholders ($1, $2) or use repository query builder.",
		FindingURL:    "https://scandrix.dev/cockpit/findings/fnd_sec_99182",
		SourceCodeURL: "https://github.com/acme/auth-service/blob/main/internal/db/users.go#L74",
	})
	emails = append(emails, emailItem{"critical_vulnerability_alert", "Developer Workflow", "Critical Vulnerability Alert", sVuln, hVuln})

	sWeekly, hWeekly := templates.RenderWeeklyScanDigest(templates.WeeklyScanDigestDetails{
		RecipientName:          "Alex Rivera",
		OrgName:                "Acme Engineering",
		WeekDateRange:          "Sep 30 - Oct 07, 2026",
		TotalPRsReviewed:       48,
		VulnerabilitiesBlocked: 14,
		CriticalBlocked:        3,
		HoursSaved:             18.5,
		HealthScore:            98,
		TopRepos: []templates.DigestRepoItem{
			{Repository: "acme/auth-service", PRsScanned: 24, IssuesBlocked: 7, HealthGrade: "A+"},
			{Repository: "acme/payment-api", PRsScanned: 16, IssuesBlocked: 5, HealthGrade: "A"},
			{Repository: "acme/web-frontend", PRsScanned: 8, IssuesBlocked: 2, HealthGrade: "A"},
		},
		DashboardURL: "https://scandrix.dev/cockpit",
	})
	emails = append(emails, emailItem{"weekly_digest", "Developer Workflow", "Weekly Scan Summary Digest", sWeekly, hWeekly})

	sPR, hPR := templates.RenderPRReviewCompleted(templates.PRReviewCompletedDetails{
		RecipientName:    "Sarah Chen",
		OrgName:          "Acme Engineering",
		RepoName:         "acme/payment-api",
		PRNumber:         189,
		PRTitle:          "feat: implement OAuth2 PKCE token exchange",
		Author:           "Sarah Chen",
		Verdict:          "Changes Requested",
		CriticalCount:    1,
		HighCount:        1,
		MediumCount:      1,
		SuggestionsCount: 3,
		FilesReviewed:    6,
		HeadSHA:          "8f4c12a9",
		BaseBranch:       "main",
		HeadBranch:       "feat/oauth2-pkce",
		DrixyNotes:       "Drixy identified a missing state validation check on the OAuth callback and an unpinned webhook comparison helper. Review the inline comments before merging.",
		TopFindings: []templates.PRReviewFindingSummary{
			{Severity: "CRITICAL", FilePath: "internal/auth/oauth_callback.go", Line: 84, Title: "Missing OAuth2 state validation allows CSRF account linking"},
			{Severity: "HIGH", FilePath: "internal/webhooks/signature.go", Line: 42, Title: "Use subtle.ConstantTimeCompare for HMAC verification"},
			{Severity: "MEDIUM", FilePath: "internal/auth/pkce.go", Line: 29, Title: "Enforce S256 code challenge method exclusively"},
		},
		ReviewURL:    "https://github.com/acme/payment-api/pull/189#pullrequestreview-88192",
		DashboardURL: "https://app.scandrix.dev/reviews/189",
	})
	emails = append(emails, emailItem{"pr_review_completed", "Developer Workflow", "PR Review Completed (Drixy)", sPR, hPR})

	// --- 3. Account & Lifecycle ---
	sTrialStart, hTrialStart := templates.RenderTrialStarted(templates.TrialStartedDetails{
		RecipientName:      "Alex Rivera",
		OrgName:            "Acme Engineering",
		PlanTier:           "Teams Plan",
		TrialDays:          14,
		TrialEndDate:       time.Now().AddDate(0, 0, 14),
		IncludedCreditsUSD: 5,
		DashboardURL:       "https://scandrix.dev/cockpit",
	})
	emails = append(emails, emailItem{"trial_started", "Account & Lifecycle", "Free Trial Started", sTrialStart, hTrialStart})

	sTrial, hTrial := templates.RenderTrialExpiring(templates.TrialExpiringDetails{
		RecipientName: "Alex Rivera",
		OrgName:       "Acme Engineering",
		DaysRemaining: 3,
		TrialEndDate:  time.Now().AddDate(0, 0, 3),
		PRsScanned:    64,
		IssuesBlocked: 9,
		HoursSaved:    14.2,
		UpgradeURL:    "https://scandrix.dev/cockpit/billing/upgrade",
	})
	emails = append(emails, emailItem{"trial_expiring", "Account & Lifecycle", "Trial Expiring in 3 Days", sTrial, hTrial})

	sTrialEnd, hTrialEnd := templates.RenderTrialEnded(templates.TrialEndedDetails{
		RecipientName: "Alex Rivera",
		OrgName:       "Acme Engineering",
		EndedAt:       time.Now().UTC(),
		PRsScanned:    64,
		IssuesBlocked: 9,
		UpgradeURL:    "https://scandrix.dev/settings/subscription",
	})
	emails = append(emails, emailItem{"trial_ended", "Account & Lifecycle", "Free Trial Ended", sTrialEnd, hTrialEnd})

	sCredits, hCredits := templates.RenderCreditsPurchased(templates.CreditsPurchasedDetails{
		RecipientName:   "Alex Rivera",
		OrgName:         "Acme Engineering",
		CreditAmountUSD: 25.00,
		ChargeAmountUSD: 25.00,
		OrderID:         "order_credits_1234",
		PaymentID:       "pay_credits_5678",
		WalletURL:       "https://scandrix.dev/byok#scandrix",
	})
	emails = append(emails, emailItem{"credits_purchased", "Billing & Payments", "AI Credits Purchased", sCredits, hCredits})

	s80, h80 := templates.RenderUsageThresholdWarning(templates.UsageThresholdDetails{
		RecipientName: "Alex Rivera",
		OrgName:       "Acme Engineering",
		PlanTier:      "Teams",
		PercentUsed:   80,
		UsedUnits:     40000000,
		LimitUnits:    50000000,
		UnitType:      "Tokens",
		ResetDate:     time.Now().AddDate(0, 0, 7),
		UpgradeURL:    "https://scandrix.dev/cockpit/billing",
	})
	emails = append(emails, emailItem{"usage_threshold_80", "Account & Lifecycle", "Usage Threshold Warning (80%)", s80, h80})

	s100, h100 := templates.RenderUsageThresholdWarning(templates.UsageThresholdDetails{
		RecipientName: "Alex Rivera",
		OrgName:       "Acme Engineering",
		PlanTier:      "Teams",
		PercentUsed:   100,
		UsedUnits:     50000000,
		LimitUnits:    50000000,
		UnitType:      "Tokens",
		ResetDate:     time.Now().AddDate(0, 0, 7),
		UpgradeURL:    "https://scandrix.dev/cockpit/billing",
	})
	emails = append(emails, emailItem{"usage_threshold_100", "Account & Lifecycle", "Usage Quota Exceeded (100%)", s100, h100})

	sWelcome, hWelcome := templates.RenderNewUserWelcome("Alex Rivera", "https://scandrix.dev/cockpit")
	emails = append(emails, emailItem{"user_welcome", "Account & Lifecycle", "New User Welcome", sWelcome, hWelcome})

	sSub, hSub := templates.RenderSubscriptionWelcome("Alex Rivera", "Acme Engineering", "TEAM", 0, []string{"claude-sonnet-5", "gpt-5.6-terra", "gemini-3.7-flash"}, "https://scandrix.dev/cockpit")
	emails = append(emails, emailItem{"subscription_welcome", "Account & Lifecycle", "Subscription Welcome", sSub, hSub})

	sInvite, hInvite := templates.RenderTeamInvite("Sarah Chen", "dev@acmecorp.dev", "Acme Engineering", "Senior Security Engineer", "https://scandrix.dev/invite/accept?token=invite_demo_token")
	emails = append(emails, emailItem{"team_invite", "Account & Lifecycle", "Team Invitation", sInvite, hInvite})

	// --- 4. Billing & Receipts ---
	sInv, hInv := templates.RenderInvoiceReceipt(sampleInvoice)
	emails = append(emails, emailItem{"invoice_receipt", "Billing & Payments", "Invoice Receipt", sInv, hInv})

	sFail, hFail := templates.RenderPaymentFailed("Alex Rivera", "Acme Engineering", "Teams", "ord_99881122", "Card declined by issuing bank (insufficient funds)", "https://scandrix.dev/cockpit/billing?retry=1")
	emails = append(emails, emailItem{"payment_failed", "Billing & Payments", "Payment Failed Alert", sFail, hFail})

	sPwdChanged, hPwdChanged := templates.RenderPasswordChanged(templates.PasswordChangedDetails{
		RecipientName:  "Alex Rivera",
		IPAddress:      "198.51.100.42",
		Device:         "macOS 15.3 · Chrome 124",
		ChangedAt:      time.Now().UTC(),
		LockAccountURL: "https://app.scandrix.dev/settings/profile",
	})
	emails = append(emails, emailItem{"password_changed", "Security & Auth", "Password Changed Alert", sPwdChanged, hPwdChanged})

	sSSO, hSSO := templates.RenderSSOStatusChanged(templates.SSOStatusChangedDetails{
		RecipientName: "Alex Rivera",
		OrgName:       "Acme Engineering",
		Protocol:      "SAML 2.0",
		Enabled:       true,
		ActorEmail:    "alex@acmecorp.dev",
		Domains:       []string{"acmecorp.dev"},
		SecurityURL:   "https://app.scandrix.dev/organization/sso",
	})
	emails = append(emails, emailItem{"sso_status_changed", "Security & Auth", "SSO Status Changed", sSSO, hSSO})

	sEmailChange, hEmailChange := templates.RenderEmailChangeVerification(templates.EmailChangeVerificationDetails{
		RecipientName: "Alex Rivera",
		OldEmail:      "alex@acmecorp.dev",
		NewEmail:      "alex.rivera@acmecorp.dev",
		VerifyURL:     "https://app.scandrix.dev/auth/confirm-email?token=demo",
	})
	emails = append(emails, emailItem{"email_change_verification", "Security & Auth", "Email Change Verification", sEmailChange, hEmailChange})

	sRole, hRole := templates.RenderRoleOrMembershipChanged(templates.RoleOrMembershipChangedDetails{
		RecipientName: "Sarah Chen",
		OrgName:       "Acme Engineering",
		Action:        "Role permissions updated",
		PreviousRole:  "member",
		NewRole:       "admin",
		ActorEmail:    "alex@acmecorp.dev",
		SettingsURL:   "https://app.scandrix.dev/organization/general",
	})
	emails = append(emails, emailItem{"role_or_membership_changed", "Account & Lifecycle", "Role / Membership Changed", sRole, hRole})

	sInviteAcc, hInviteAcc := templates.RenderInvitationAccepted(templates.InvitationAcceptedDetails{
		InviterName:  "Alex Rivera",
		InviteeName:  "Sarah Chen",
		InviteeEmail: "sarah@acmecorp.dev",
		OrgName:      "Acme Engineering",
		Role:         "member",
		TeamURL:      "https://app.scandrix.dev/organization/general",
	})
	emails = append(emails, emailItem{"invitation_accepted", "Account & Lifecycle", "Invitation Accepted", sInviteAcc, hInviteAcc})

	sDisc, hDisc := templates.RenderIntegrationDisconnected(templates.IntegrationDisconnectedDetails{
		RecipientName: "Alex Rivera",
		OrgName:       "Acme Engineering",
		Provider:      "GitHub",
		ActorEmail:    "alex@acmecorp.dev",
		Reason:        "Disconnected by workspace administrator",
		ReconnectURL:  "https://app.scandrix.dev/integrations",
	})
	emails = append(emails, emailItem{"integration_disconnected", "Account & Lifecycle", "Integration Disconnected", sDisc, hDisc})

	sSeat, hSeat := templates.RenderSeatReclaimed(templates.SeatReclaimedDetails{
		RecipientName:  "Marcus Vance",
		OrgName:        "Acme Engineering",
		InactivityDays: 30,
		SeatsURL:       "https://app.scandrix.dev/settings/subscription",
	})
	emails = append(emails, emailItem{"seat_reclaimed", "Account & Lifecycle", "Seat Reclaimed Notice", sSeat, hSeat})

	sWsDel, hWsDel := templates.RenderWorkspaceDeleted(templates.WorkspaceDeletedDetails{
		RecipientName: "Alex Rivera",
		OrgName:       "Acme Staging",
		ActorEmail:    "alex@acmecorp.dev",
		DeletedAt:     time.Now().UTC(),
	})
	emails = append(emails, emailItem{"workspace_deleted", "Account & Lifecycle", "Workspace Deleted", sWsDel, hWsDel})

	sExport, hExport := templates.RenderDataExportReady(templates.DataExportReadyDetails{
		RecipientName: "Alex Rivera",
		OrgName:       "Acme Engineering",
		ExportType:    "Audit Warehouse Export",
		RecordCount:   248,
		DownloadURL:   "https://app.scandrix.dev/organization/audit-logs",
		ExpiresAt:     time.Now().UTC().Add(24 * time.Hour),
	})
	emails = append(emails, emailItem{"data_export_ready", "Account & Lifecycle", "Data Export Ready", sExport, hExport})

	sCancel, hCancel := templates.RenderSubscriptionCancelled(templates.SubscriptionCancelledDetails{
		SubscriberName: "Alex Rivera",
		OrgName:        "Acme Engineering",
		PlanTier:       "PRO_TEAM",
		EffectiveDate:  time.Now().UTC(),
		Reason:         "Cancelled via billing portal",
		BillingURL:     "https://app.scandrix.dev/billing",
	})
	emails = append(emails, emailItem{"subscription_cancelled", "Billing & Payments", "Subscription Cancelled", sCancel, hCancel})

	sRefund, hRefund := templates.RenderRefundIssued(templates.RefundIssuedDetails{
		SubscriberName:  "Alex Rivera",
		OrgName:         "Acme Engineering",
		AmountFormatted: "$49.00 USD",
		PaymentID:       "pay_77334411",
		OrderID:         "ord_99881122",
		Reason:          "FULL_REFUND",
		BillingURL:      "https://app.scandrix.dev/billing",
	})
	emails = append(emails, emailItem{"refund_issued", "Billing & Payments", "Refund Issued Receipt", sRefund, hRefund})

	sLicExp, hLicExp := templates.RenderLicenseExpiring(templates.LicenseExpiringDetails{
		RecipientName: "Alex Rivera",
		OrgName:       "Acme Engineering",
		PlanTier:      "ENTERPRISE",
		DaysRemaining: 7,
		ExpiresAt:     time.Now().UTC().AddDate(0, 0, 7),
		RenewalURL:    "https://app.scandrix.dev/settings/subscription",
	})
	emails = append(emails, emailItem{"license_expiring", "Billing & Payments", "License Expiring Reminder", sLicExp, hLicExp})

	for _, dir := range outDirs {
		for _, e := range emails {
			filePath := filepath.Join(dir, fmt.Sprintf("%s.html", e.id))
			if err := os.WriteFile(filePath, []byte(e.html), 0644); err != nil {
				panic(err)
			}
			fmt.Printf("Wrote: %s\n", filePath)
		}

		pdfPath := filepath.Join(dir, "sample-invoice.pdf")
		if err := os.WriteFile(pdfPath, samplePDFBytes, 0644); err != nil {
			panic(err)
		}
		fmt.Printf("Wrote PDF: %s\n", pdfPath)

		// Also generate an interactive index.html viewer
		indexHTML := `<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="UTF-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <title>ScanDrix Email Templates · Brand Theme & Noise Effect</title>
  <style>
    * { box-sizing: border-box; margin: 0; padding: 0; }
    body { 
      font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif; 
      background: #060812; 
      color: #f8fafc; 
      display: flex; 
      height: 100vh; 
      overflow: hidden; 
    }
    #sidebar { 
      width: 350px; 
      background: #0a0e1c; 
      border-right: 1px solid rgba(255, 255, 255, 0.08); 
      display: flex; 
      flex-direction: column; 
    }
    .header { 
      padding: 20px 24px; 
      border-bottom: 1px solid rgba(255, 255, 255, 0.08); 
      display: flex; 
      align-items: center; 
      justify-content: space-between; 
      background: linear-gradient(180deg, #0d152a 0%, #0a0e1c 100%);
    }
    .logo-container { display: flex; align-items: center; gap: 10px; }
    .logo-text { font-size: 18px; font-weight: 800; color: #ffffff; letter-spacing: -0.5px; }
    .badge { 
      font-size: 10px; 
      padding: 3px 8px; 
      border-radius: 9999px; 
      background: rgba(239, 133, 87, 0.15); 
      color: #fdba74; 
      font-weight: 700; 
      border: 1px solid rgba(239, 133, 87, 0.35); 
      text-transform: uppercase; 
      letter-spacing: 0.05em; 
    }
    .nav-list { list-style: none; overflow-y: auto; flex: 1; padding: 12px; }
    .category-header { 
      font-size: 10.5px; 
      font-weight: 700; 
      text-transform: uppercase; 
      letter-spacing: 0.06em; 
      color: #ef8557; 
      padding: 14px 14px 6px 14px; 
    }
    .nav-item { 
      padding: 11px 14px; 
      border-radius: 8px; 
      margin-bottom: 4px; 
      cursor: pointer; 
      transition: all 0.15s ease; 
      border: 1px solid transparent; 
    }
    .nav-item:hover { background: #11182c; border-color: rgba(255, 255, 255, 0.06); }
    .nav-item.active { 
      background: linear-gradient(135deg, rgba(239, 133, 87, 0.18) 0%, rgba(37, 99, 235, 0.22) 100%); 
      border-color: rgba(239, 133, 87, 0.4); 
    }
    .nav-item.active .nav-title { color: #ffffff; }
    .nav-item.active .nav-subject { color: #fdba74; }
    .nav-title { font-size: 13.5px; font-weight: 600; color: #e2e8f0; margin-bottom: 3px; }
    .nav-subject { font-size: 11.5px; color: #94a3b8; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
    #main { flex: 1; display: flex; flex-direction: column; background: #060812; }
    #topbar { 
      padding: 14px 24px; 
      background: #0a0e1c; 
      border-bottom: 1px solid rgba(255, 255, 255, 0.08); 
      display: flex; 
      align-items: center; 
      justify-content: space-between; 
    }
    .topbar-info { display: flex; flex-direction: column; max-width: 65%; }
    .active-subject { font-size: 14px; font-weight: 600; color: #ffffff; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
    .viewport-controls { display: flex; gap: 8px; }
    .viewport-btn { 
      background: #11182c; 
      border: 1px solid rgba(255, 255, 255, 0.1); 
      color: #94a3b8; 
      padding: 7px 14px; 
      border-radius: 6px; 
      font-size: 12px; 
      cursor: pointer; 
      transition: all 0.2s; 
      font-weight: 600; 
    }
    .viewport-btn.active, .viewport-btn:hover { 
      color: #ffffff; 
      background: #ef8557; 
      border-color: #ef8557; 
    }
    #preview-container { 
      flex: 1; 
      display: flex; 
      justify-content: center; 
      align-items: center; 
      padding: 24px; 
      overflow: auto; 
      background-color: #060812;
      background-image: 
        radial-gradient(ellipse at 50% -10%, rgba(249, 115, 22, 0.16) 0%, rgba(29, 78, 216, 0.20) 45%, rgba(6, 8, 18, 0) 80%),
        url('assets/noise.png');
      background-repeat: repeat;
    }
    #preview-frame { 
      border: 1px solid rgba(255, 255, 255, 0.12); 
      border-radius: 16px; 
      box-shadow: 0 25px 70px -15px rgba(0, 0, 0, 0.9), 0 0 40px -10px rgba(29, 78, 216, 0.3); 
      background: #060812; 
      transition: width 0.2s ease; 
      height: 100%; 
      width: 100%; 
      max-width: 600px; 
    }
  </style>
</head>
<body>
  <div id="sidebar">
    <div class="header">
      <div class="logo-container">
        <img src="assets/footer_logo.png" alt="ScanDrix" width="24" height="22" style="display: block; opacity: 0.95;" />
        <div class="logo-text">ScanDrix <span style="font-size: 12px; font-weight: 500; color: #94a3b8;">Emails</span></div>
      </div>
      <div class="badge">Brand Noise</div>
    </div>
    <ul class="nav-list" id="nav-list"></ul>
  </div>
  <div id="main">
    <div id="topbar">
      <div class="topbar-info">
        <span style="font-size: 10.5px; text-transform: uppercase; letter-spacing: 0.05em; color: #ef8557;">Active Email Subject</span>
        <span class="active-subject" id="active-subject">...</span>
      </div>
      <div class="viewport-controls">
        <button class="viewport-btn active" onclick="setMode('desktop')">Desktop (600px)</button>
        <button class="viewport-btn" onclick="setMode('mobile')">Mobile (390px)</button>
        <button class="viewport-btn" onclick="openRaw()">Open HTML ↗</button>
        <button class="viewport-btn" onclick="window.open('sample-invoice.pdf', '_blank')">Invoice PDF ↗</button>
      </div>
    </div>
    <div id="preview-container">
      <iframe id="preview-frame" src=""></iframe>
    </div>
  </div>

  <script>
    const emailData = [
`
		for _, e := range emails {
			indexHTML += fmt.Sprintf("      { id: %q, category: %q, name: %q, subject: %q, file: %q },\n", e.id, e.category, e.name, e.subject, fmt.Sprintf("%s.html", e.id))
		}
		indexHTML += `    ];

    let current = emailData[0];
    const navList = document.getElementById("nav-list");
    const frame = document.getElementById("preview-frame");
    const subjectEl = document.getElementById("active-subject");

    let currentCat = "";
    emailData.forEach((item, idx) => {
      if (item.category !== currentCat) {
        currentCat = item.category;
        const catHeader = document.createElement("li");
        catHeader.className = "category-header";
        catHeader.textContent = currentCat;
        navList.appendChild(catHeader);
      }
      const li = document.createElement("li");
      li.className = "nav-item" + (idx === 0 ? " active" : "");
      const titleEl = document.createElement("div");
      titleEl.className = "nav-title";
      titleEl.textContent = item.name;
      const subjEl = document.createElement("div");
      subjEl.className = "nav-subject";
      subjEl.textContent = item.subject;
      li.appendChild(titleEl);
      li.appendChild(subjEl);
      li.onclick = () => selectEmail(item, li);
      navList.appendChild(li);
    });

    function selectEmail(item, el) {
      current = item;
      document.querySelectorAll(".nav-item").forEach(i => i.classList.remove("active"));
      if (el) el.classList.add("active");
      subjectEl.textContent = item.subject;
      frame.src = item.file;
    }

    function setMode(mode) {
      document.querySelectorAll(".viewport-btn").forEach(b => b.classList.remove("active"));
      if (mode === "desktop") {
        frame.style.maxWidth = "600px";
        event.target.classList.add("active");
      } else if (mode === "mobile") {
        frame.style.maxWidth = "390px";
        event.target.classList.add("active");
      }
    }

    function openRaw() {
      if (current) window.open(current.file, "_blank");
    }

    // Initialize with first item
    const firstItem = document.querySelector(".nav-item");
    if (firstItem) selectEmail(emailData[0], firstItem);
  </script>
</body>
</html>`

		indexPath := filepath.Join(dir, "index.html")
		if err := os.WriteFile(indexPath, []byte(indexHTML), 0644); err != nil {
			panic(err)
		}
		fmt.Printf("Wrote Index: %s\n", indexPath)
	}
}
