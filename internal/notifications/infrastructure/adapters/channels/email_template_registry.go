package channels

import (
	"fmt"
	"html"
	"strings"
	"time"

	"github.com/scandrix/backend/internal/notifications/domain/catalog"
	"github.com/scandrix/backend/internal/notifications/templates"
)

// EmailTemplateContext provides ambient runtime configuration for building URLs in emails.
type EmailTemplateContext struct {
	WebURL string
}

// ResolvedEmail encapsulates the message elements produced by a registered email template builder.
type ResolvedEmail struct {
	From    string
	Subject string
	HTML    string
	ReplyTo string
}

// EmailTemplateRegistry stores and evaluates email template builders across all events.
type EmailTemplateRegistry struct {
	webURL string
}

// NewEmailTemplateRegistry initializes an email template registry.
func NewEmailTemplateRegistry(webURL string) *EmailTemplateRegistry {
	if webURL == "" {
		webURL = "https://app.scandrix.dev"
	}
	return &EmailTemplateRegistry{webURL: webURL}
}

// ResolveEmail formats the email subject, from address, and responsive HTML body for an event.
func (r *EmailTemplateRegistry) ResolveEmail(event catalog.Event, payload map[string]interface{}) *ResolvedEmail {
	fromDefault := "ScanDrix <notifications@scandrix.dev>"
	fromSecurity := "ScanDrix Security <security@scandrix.dev>"
	fromBilling := "ScanDrix Billing <billing@scandrix.dev>"
	replyTo := "support@scandrix.dev"

	switch event {
	case catalog.EventAuthEmailConfirmation:
		token := getString(payload, "token")
		org := getStringDefault(payload, "organizationName", "your workspace")
		ctaURL := fmt.Sprintf("%s/auth/confirm-email?token=%s", r.webURL, token)
		title := "Confirm your email address"
		bodyHTML := fmt.Sprintf(`
			<p>Welcome to ScanDrix! Please confirm your email address to activate your account and access <strong>%s</strong>.</p>
			<p>This verification link expires in 24 hours. If you did not create this account, you can safely disregard this message.</p>
		`, html.EscapeString(org))
		return &ResolvedEmail{
			From:    fromSecurity,
			Subject: "Confirm your email for ScanDrix",
			HTML:    templates.RenderBrandLayout("Verify your ScanDrix account", title, bodyHTML, "Confirm Email", ctaURL),
			ReplyTo: replyTo,
		}

	case catalog.EventAuthForgotPassword:
		token := getString(payload, "token")
		name := getStringDefault(payload, "name", "there")
		ctaURL := fmt.Sprintf("%s/reset-password?token=%s", r.webURL, token)
		subj, body := templates.RenderPasswordResetWithDetails(templates.PasswordResetDetails{
			RecipientName:  name,
			ResetURL:       ctaURL,
			Device:         getString(payload, "device"),
			IPAddress:      getString(payload, "ip"),
			Location:       getString(payload, "location"),
			RequestedAt:    time.Now(),
			LockAccountURL: fmt.Sprintf("%s/settings", r.webURL),
		})
		return &ResolvedEmail{
			From:    fromSecurity,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventAuthNewDeviceLogin:
		subj, body := templates.RenderNewDeviceLogin(templates.NewDeviceLoginDetails{
			RecipientName:  getStringDefault(payload, "recipientName", "there"),
			Device:         getString(payload, "device"),
			IPAddress:      getString(payload, "ip"),
			Location:       getString(payload, "location"),
			LoginTime:      time.Now(),
			LockAccountURL: fmt.Sprintf("%s/settings", r.webURL),
			ActivityURL:    fmt.Sprintf("%s/settings", r.webURL),
		})
		return &ResolvedEmail{
			From:    fromSecurity,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventAuthApiKeyCreated:
		subj, body := templates.RenderTeamAPIKeyCreated(templates.TeamAPIKeyCreatedDetails{
			RecipientName: getStringDefault(payload, "recipientName", "there"),
			OrgName:       getStringDefault(payload, "organizationName", "your workspace"),
			KeyName:       getString(payload, "keyName"),
			KeyPrefix:     getStringDefault(payload, "keyPrefix", "scandrix_live_..."),
			CreatedBy:     getString(payload, "createdBy"),
			Scopes:        getStrings(payload, "scopes"),
			CreatedAt:     time.Now(),
			ManageKeysURL: fmt.Sprintf("%s/organization", r.webURL),
		})
		return &ResolvedEmail{
			From:    fromSecurity,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventTeamMemberInvited:
		inviter := getStringDefault(payload, "inviterEmail", "A teammate")
		inviteLink := getStringDefault(payload, "inviteLink", r.webURL+"/join")
		title := "You've been invited to join ScanDrix"
		bodyHTML := fmt.Sprintf(`
			<p><strong>%s</strong> has invited you to collaborate on automated code reviews with ScanDrix.</p>
			<p>Join your team to get automated AI code reviews, custom security rules, and real-time PR insights.</p>
		`, html.EscapeString(inviter))
		return &ResolvedEmail{
			From:    fromDefault,
			Subject: "You've been invited to join ScanDrix",
			HTML:    templates.RenderBrandLayout("Team collaboration invite", title, bodyHTML, "Accept Invitation", inviteLink),
			ReplyTo: replyTo,
		}

	case catalog.EventDrixyRulesGenerated:
		org := getStringDefault(payload, "organizationName", "your workspace")
		rules := getStrings(payload, "rules")
		ctaURL := r.webURL + "/library/drixy-rules"
		title := "New Drixy rules generated"
		var listItems strings.Builder
		for _, rule := range rules {
			listItems.WriteString(fmt.Sprintf("<li>%s</li>", html.EscapeString(rule)))
		}
		if len(rules) == 0 {
			listItems.WriteString("<li>New repository conventions learned from recent PR reviews.</li>")
		}
		bodyHTML := fmt.Sprintf(`
			<p>Drixy has analyzed your recent code reviews for <strong>%s</strong> and synthesized new custom review rules:</p>
			<ul style="margin: 16px 0; padding-left: 20px; line-height: 1.8;">
				%s
			</ul>
			<p>Review these suggestions and approve the rules you want active in your automated review pipeline.</p>
		`, html.EscapeString(org), listItems.String())
		return &ResolvedEmail{
			From:    fromDefault,
			Subject: "New Drixy rules generated for " + org,
			HTML:    templates.RenderBrandLayout("New custom review rules", title, bodyHTML, "Review Rules", ctaURL),
			ReplyTo: replyTo,
		}

	case catalog.EventSSODomainVerification:
		domain := getString(payload, "domain")
		org := getStringDefault(payload, "organizationName", "your organization")
		token := getString(payload, "token")
		ctaURL := fmt.Sprintf("%s/organization/sso?verify=%s", r.webURL, token)
		title := "Verify your SSO domain"
		bodyHTML := fmt.Sprintf(`
			<p>To enable SAML Single Sign-On for <strong>%s</strong>, please complete verification for the domain <code>%s</code>.</p>
			<p>Click the button below to confirm domain ownership.</p>
		`, html.EscapeString(org), html.EscapeString(domain))
		return &ResolvedEmail{
			From:    fromSecurity,
			Subject: "Verify your SSO domain for ScanDrix: " + domain,
			HTML:    templates.RenderBrandLayout("SSO domain verification", title, bodyHTML, "Verify Domain", ctaURL),
			ReplyTo: replyTo,
		}

	case catalog.EventRepoReport:
		ctaURL := r.webURL + "/cockpit"
		title := "Your ScanDrix repository digest is ready"
		bodyHTML := `
			<p>Your weekly repository code quality and review digest is now available.</p>
			<p>Check out key metrics: PR review turnaround times, recurring rule infractions, and automated suggestion acceptance rates.</p>
		`
		return &ResolvedEmail{
			From:    fromDefault,
			Subject: "Your ScanDrix Repository Digest",
			HTML:    templates.RenderBrandLayout("Weekly code quality metrics", title, bodyHTML, "View Repo Digest", ctaURL),
			ReplyTo: replyTo,
		}

	case catalog.EventOrgReport:
		ctaURL := r.webURL + "/cockpit"
		title := "Your ScanDrix organization recap is ready"
		bodyHTML := `
			<p>Here is your high-level overview of team velocity, security compliance, and review automated approvals this past week.</p>
		`
		return &ResolvedEmail{
			From:    fromDefault,
			Subject: "Your ScanDrix Organization Recap",
			HTML:    templates.RenderBrandLayout("Organization code review report", title, bodyHTML, "Open Cockpit", ctaURL),
			ReplyTo: replyTo,
		}

	case catalog.EventReviewCompleted:
		reviewURL := getString(payload, "reviewUrl")
		if reviewURL == "" {
			reviewURL = getString(payload, "prUrl")
		}
		if reviewURL == "" {
			reviewURL = getString(payload, "ctaUrl")
		}
		notes := getString(payload, "drixyNotes")
		if notes == "" {
			notes = getString(payload, "summary")
		}
		zeroRetention, _ := payload["zeroRetention"].(bool)
		var topFindings []templates.PRReviewFindingSummary
		if rawList, ok := payload["topFindings"].([]interface{}); ok && !zeroRetention {
			for _, item := range rawList {
				if m, ok := item.(map[string]interface{}); ok {
					topFindings = append(topFindings, templates.PRReviewFindingSummary{
						Severity: getString(m, "severity"),
						FilePath: getString(m, "filePath"),
						Line:     getInt(m, "line"),
						Title:    getString(m, "title"),
						Category: getString(m, "category"),
					})
				}
			}
		}
		subj, body := templates.RenderPRReviewCompleted(templates.PRReviewCompletedDetails{
			RecipientName:    getStringDefault(payload, "recipientName", "there"),
			OrgName:          getStringDefault(payload, "organizationName", "your workspace"),
			RepoName:         getString(payload, "repoName"),
			PRNumber:         getInt(payload, "prNumber"),
			PRTitle:          getString(payload, "prTitle"),
			Author:           getString(payload, "author"),
			Verdict:          getStringDefault(payload, "verdict", "Approved"),
			CriticalCount:    getInt(payload, "criticalCount"),
			HighCount:        getInt(payload, "highCount"),
			MediumCount:      getInt(payload, "mediumCount"),
			LowCount:         getInt(payload, "lowCount"),
			SuggestionsCount: getInt(payload, "suggestionsCount"),
			FilesReviewed:    getInt(payload, "filesReviewed"),
			HeadSHA:          getString(payload, "headSha"),
			BaseBranch:       getString(payload, "baseBranch"),
			DrixyNotes:       notes,
			TopFindings:      topFindings,
			ReviewURL:        reviewURL,
			DashboardURL:     getString(payload, "dashboardUrl"),
			PreferencesURL:   r.webURL + "/organization/notifications",
			ZeroRetention:    zeroRetention,
		})
		return &ResolvedEmail{
			From:    fromDefault,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventCriticalVulnerability:
		subj, body := templates.RenderCriticalVulnerabilityAlert(templates.CriticalVulnerabilityAlertDetails{
			RecipientName: getStringDefault(payload, "recipientName", "there"),
			OrgName:       getStringDefault(payload, "organizationName", "your workspace"),
			Repository:    getString(payload, "repoName"),
			BranchOrPR:    getString(payload, "branchOrPr"),
			Severity:      getStringDefault(payload, "severity", "CRITICAL"),
			FindingTitle:  getString(payload, "title"),
			RuleID:        getString(payload, "ruleId"),
			FilePath:      getString(payload, "filePath"),
			LineNumber:    getInt(payload, "lineNumber"),
			Description:   getString(payload, "description"),
			Remediation:   getString(payload, "remediation"),
			FindingURL:    getStringDefault(payload, "findingUrl", fmt.Sprintf("%s/issues", r.webURL)),
			SourceCodeURL: getString(payload, "sourceCodeUrl"),
		})
		return &ResolvedEmail{
			From:    fromSecurity,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventReviewAutoApproved:
		repo := getStringDefault(payload, "repoName", "Repository")
		prURL := getString(payload, "prUrl")
		title := "Pull request auto-approved"
		bodyHTML := fmt.Sprintf(`
			<p>A pull request in <strong>%s</strong> passed all automated quality, security, and rule checks and was auto-approved by Drixy.</p>
		`, html.EscapeString(repo))
		return &ResolvedEmail{
			From:    fromDefault,
			Subject: fmt.Sprintf("[%s] PR Auto-Approved by Drixy", repo),
			HTML:    templates.RenderBrandLayout("PR auto-approved", title, bodyHTML, "View Pull Request", prURL),
			ReplyTo: replyTo,
		}

	case catalog.EventReviewFailed:
		repo := getStringDefault(payload, "repoName", "Repository")
		reason := getStringDefault(payload, "reason", "review runner failure")
		prURL := getString(payload, "prUrl")
		title := "Automated code review failed"
		bodyHTML := fmt.Sprintf(`
			<p>Drixy could not complete the review for a pull request in <strong>%s</strong>.</p>
			<div style="background-color: #fee2e2; border-left: 4px solid #ef4444; padding: 12px 16px; margin: 16px 0; border-radius: 4px; color: #991b1b;">
				<strong>Error:</strong> %s
			</div>
		`, html.EscapeString(repo), html.EscapeString(reason))
		return &ResolvedEmail{
			From:    fromDefault,
			Subject: fmt.Sprintf("[%s] Code review failed", repo),
			HTML:    templates.RenderBrandLayout("Code review error", title, bodyHTML, "Inspect Review", prURL),
			ReplyTo: replyTo,
		}

	case catalog.EventReviewSkippedNoLicense:
		repo := getStringDefault(payload, "repoName", "Repository")
		author := getStringDefault(payload, "authorUsername", "Contributor")
		ownerContact := getStringDefault(payload, "ownerContact", "your workspace administrator")
		ctaURL := r.webURL + "/organization"
		if pr := getString(payload, "prUrl"); pr != "" {
			ctaURL = pr
		}
		title := "Code review skipped — license required"
		bodyHTML := fmt.Sprintf(`
			<p>A pull request created by <strong>%s</strong> in <strong>%s</strong> was skipped because the author does not have an active seat license.</p>
			<p>Please contact %s to assign a developer license and enable reviews for this contributor.</p>
		`, html.EscapeString(author), html.EscapeString(repo), html.EscapeString(ownerContact))
		return &ResolvedEmail{
			From:    fromBilling,
			Subject: fmt.Sprintf("[%s] Review skipped (License required)", repo),
			HTML:    templates.RenderBrandLayout("Review license required", title, bodyHTML, "Manage Licenses", ctaURL),
			ReplyTo: replyTo,
		}

	case catalog.EventBillingPaymentFailed:
		org := getStringDefault(payload, "organizationName", "your workspace")
		reason := getStringDefault(payload, "failureReason", "Card payment declined")
		orderID := getStringDefault(payload, "orderId", "")
		retryURL := getStringDefault(payload, "updatePaymentUrl", r.webURL+"/billing")
		subj, body := templates.RenderPaymentFailed(
			getStringDefault(payload, "recipientName", "there"),
			org,
			getStringDefault(payload, "planTier", "Pro"),
			orderID,
			reason,
			retryURL,
		)
		return &ResolvedEmail{
			From:    fromBilling,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventBillingTrialStarted:
		days := getInt(payload, "trialDays")
		if days <= 0 {
			days = 14
		}
		byok, _ := payload["byok"].(bool)
		subj, body := templates.RenderTrialStarted(templates.TrialStartedDetails{
			RecipientName:      getStringDefault(payload, "recipientName", "there"),
			OrgName:            getStringDefault(payload, "organizationName", "your workspace"),
			PlanTier:           getStringDefault(payload, "planTier", "Team Plan"),
			TrialDays:          days,
			TrialEndDate:       time.Now().AddDate(0, 0, days),
			IncludedCreditsUSD: getFloat(payload, "includedCreditsUsd"),
			BYOK:               byok,
			DashboardURL:       fmt.Sprintf("%s/cockpit", r.webURL),
		})
		return &ResolvedEmail{
			From:    fromBilling,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventBillingTrialExpiring:
		days := getInt(payload, "daysRemaining")
		if days <= 0 {
			days = 3
		}
		subj, body := templates.RenderTrialExpiring(templates.TrialExpiringDetails{
			RecipientName: getStringDefault(payload, "recipientName", "there"),
			OrgName:       getStringDefault(payload, "organizationName", "your workspace"),
			DaysRemaining: days,
			TrialEndDate:  time.Now().AddDate(0, 0, days),
			PRsScanned:    getInt(payload, "prsScanned"),
			IssuesBlocked: getInt(payload, "issuesBlocked"),
			HoursSaved:    getFloat(payload, "hoursSaved"),
			UpgradeURL:    fmt.Sprintf("%s/settings/subscription", r.webURL),
		})
		return &ResolvedEmail{
			From:    fromBilling,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventBillingTrialEnded:
		subj, body := templates.RenderTrialEnded(templates.TrialEndedDetails{
			RecipientName: getStringDefault(payload, "recipientName", "there"),
			OrgName:       getStringDefault(payload, "organizationName", "your workspace"),
			EndedAt:       time.Now().UTC(),
			PRsScanned:    getInt(payload, "prsScanned"),
			IssuesBlocked: getInt(payload, "issuesBlocked"),
			UpgradeURL:    fmt.Sprintf("%s/settings/subscription", r.webURL),
		})
		return &ResolvedEmail{
			From:    fromBilling,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventBillingCreditsPurchased:
		autoTopUp, _ := payload["isAutoTopUp"].(bool)
		subj, body := templates.RenderCreditsPurchased(templates.CreditsPurchasedDetails{
			RecipientName:   getStringDefault(payload, "recipientName", "there"),
			OrgName:         getStringDefault(payload, "organizationName", "your workspace"),
			CreditAmountUSD: getFloat(payload, "creditUsd"),
			ChargeAmountUSD: getFloat(payload, "chargeUsd"),
			OrderID:         getString(payload, "orderId"),
			PaymentID:       getString(payload, "paymentId"),
			IsAutoTopUp:     autoTopUp,
			WalletURL:       fmt.Sprintf("%s/byok#scandrix", r.webURL),
		})
		return &ResolvedEmail{
			From:    fromBilling,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventUsageThresholdWarning:
		pct := getInt(payload, "percentage")
		if pct <= 0 {
			pct = 80
		}
		subj, body := templates.RenderUsageThresholdWarning(templates.UsageThresholdDetails{
			RecipientName: getStringDefault(payload, "recipientName", "there"),
			OrgName:       getStringDefault(payload, "organizationName", "your workspace"),
			PlanTier:      getStringDefault(payload, "planTier", "Pro Team"),
			PercentUsed:   pct,
			UsedUnits:     int64(getInt(payload, "usedTokens")),
			LimitUnits:    int64(getInt(payload, "limitTokens")),
			UnitType:      getStringDefault(payload, "unitType", "Tokens"),
			ResetDate:     time.Now().AddDate(0, 0, 7),
			UpgradeURL:    fmt.Sprintf("%s/billing", r.webURL),
		})
		return &ResolvedEmail{
			From:    fromBilling,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}


	case catalog.EventByokLlmErrorsThreshold:
		provider := getStringDefault(payload, "provider", "BYOK")
		count := getInt(payload, "errorCount")
		latest := getStringDefault(payload, "sampleError", "rate limit exceeded")
		ctaURL := r.webURL + "/settings/byok"
		title := "BYOK LLM errors exceeded threshold"
		bodyHTML := fmt.Sprintf(`
			<p>Your custom <strong>%s</strong> model provider has generated <strong>%d errors</strong> in the last 15 minutes.</p>
			<div style="background-color: #fef3c7; border-left: 4px solid #f59e0b; padding: 12px 16px; margin: 16px 0; border-radius: 4px; color: #92400e;">
				<strong>Recent error:</strong> %s
			</div>
			<p>Please check your provider credentials, rate limits, or model endpoint health.</p>
		`, html.EscapeString(provider), count, html.EscapeString(latest))
		return &ResolvedEmail{
			From:    fromSecurity,
			Subject: "Action Required: BYOK LLM Errors Exceeded Threshold",
			HTML:    templates.RenderBrandLayout("BYOK error threshold alert", title, bodyHTML, "Manage BYOK Settings", ctaURL),
			ReplyTo: replyTo,
		}

	case catalog.EventSpendLimitThresholdReached:
		pct := getInt(payload, "percentage")
		spent := getFloat(payload, "spentUsd")
		limit := getFloat(payload, "monthlyLimitUsd")
		ctaURL := r.webURL + "/settings/spend-limits"
		title := fmt.Sprintf("BYOK spend reached %d%% of monthly limit", pct)
		bodyHTML := fmt.Sprintf(`
			<p>Your BYOK LLM usage this month has reached <strong>$%.2f</strong> of your <strong>$%.2f</strong> limit (<strong>%d%%</strong>).</p>
			<p>This is an informational warning — code reviews will continue running without interruption.</p>
		`, spent, limit, pct)
		return &ResolvedEmail{
			From:    fromBilling,
			Subject: fmt.Sprintf("Notice: BYOK monthly spend has reached %d%% of limit", pct),
			HTML:    templates.RenderBrandLayout("Spend limit threshold", title, bodyHTML, "Review Spend Limits", ctaURL),
			ReplyTo: replyTo,
		}

	case catalog.EventSpendLimitExceededFinal:
		spent := getFloat(payload, "spentUsd")
		limit := getFloat(payload, "monthlyLimitUsd")
		ctaURL := r.webURL + "/settings/spend-limits"
		title := "Monthly BYOK spend limit exceeded"
		bodyHTML := fmt.Sprintf(`
			<p>Your BYOK spend has passed your monthly budget limit: <strong>$%.2f</strong> spent against <strong>$%.2f</strong> limit.</p>
			<p>To avoid unexpected cloud costs, ensure you have hard caps configured with your model provider.</p>
		`, spent, limit)
		return &ResolvedEmail{
			From:    fromBilling,
			Subject: "Alert: BYOK monthly spend limit exceeded",
			HTML:    templates.RenderBrandLayout("Monthly spend limit exceeded", title, bodyHTML, "Manage Spend Caps", ctaURL),
			ReplyTo: replyTo,
		}

	case catalog.EventRuleFileReferencesInvalid:
		count := getInt(payload, "invalidCount")
		repo := getStringDefault(payload, "repoName", "your repository")
		ctaURL := r.webURL + "/library/drixy-rules"
		title := "Drixy rule file references are invalid"
		bodyHTML := fmt.Sprintf(`
			<p>ScanDrix detected that <strong>%d custom review rules</strong> in <strong>%s</strong> reference file patterns that no longer match.</p>
			<p>These rules are temporarily bypassed during automated review runs until updated.</p>
		`, count, html.EscapeString(repo))
		return &ResolvedEmail{
			From:    fromDefault,
			Subject: fmt.Sprintf("[%s] Custom rule file references are invalid", repo),
			HTML:    templates.RenderBrandLayout("Rule file references invalid", title, bodyHTML, "Update Rules", ctaURL),
			ReplyTo: replyTo,
		}

	case catalog.EventAuthPasswordChanged:
		subj, body := templates.RenderPasswordChanged(templates.PasswordChangedDetails{
			RecipientName:  getStringDefault(payload, "recipientName", "there"),
			IPAddress:      getString(payload, "ip"),
			Device:         getString(payload, "device"),
			ChangedAt:      time.Now().UTC(),
			LockAccountURL: fmt.Sprintf("%s/settings", r.webURL),
		})
		return &ResolvedEmail{
			From:    fromSecurity,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventAuthEmailChangeRequested:
		noticeOnly, _ := payload["isSecurityNoticeForOldInbox"].(bool)
		subj, body := templates.RenderEmailChangeVerification(templates.EmailChangeVerificationDetails{
			RecipientName:               getStringDefault(payload, "recipientName", "there"),
			OldEmail:                    getString(payload, "oldEmail"),
			NewEmail:                    getString(payload, "newEmail"),
			VerifyURL:                   getStringDefault(payload, "verifyUrl", fmt.Sprintf("%s/settings/profile", r.webURL)),
			IsSecurityNoticeForOldInbox: noticeOnly,
		})
		return &ResolvedEmail{
			From:    fromSecurity,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventSSOStatusChanged:
		enabled, _ := payload["enabled"].(bool)
		subj, body := templates.RenderSSOStatusChanged(templates.SSOStatusChangedDetails{
			RecipientName: getStringDefault(payload, "recipientName", "there"),
			OrgName:       getStringDefault(payload, "organizationName", "your workspace"),
			Protocol:      getStringDefault(payload, "protocol", "SSO"),
			Enabled:       enabled,
			ActorEmail:    getString(payload, "actorEmail"),
			Domains:       getStrings(payload, "domains"),
			SecurityURL:   fmt.Sprintf("%s/organization/sso", r.webURL),
		})
		return &ResolvedEmail{
			From:    fromSecurity,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventTeamInvitationAccepted:
		subj, body := templates.RenderInvitationAccepted(templates.InvitationAcceptedDetails{
			InviterName:  getStringDefault(payload, "inviterName", "there"),
			InviteeName:  getString(payload, "inviteeName"),
			InviteeEmail: getString(payload, "inviteeEmail"),
			OrgName:      getStringDefault(payload, "organizationName", "your workspace"),
			Role:         getStringDefault(payload, "role", "member"),
			TeamURL:      fmt.Sprintf("%s/organization/general", r.webURL),
		})
		return &ResolvedEmail{
			From:    fromDefault,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventIntegrationDisconnected:
		subj, body := templates.RenderIntegrationDisconnected(templates.IntegrationDisconnectedDetails{
			RecipientName: getStringDefault(payload, "recipientName", "there"),
			OrgName:       getStringDefault(payload, "organizationName", "your workspace"),
			Provider:      getStringDefault(payload, "provider", "SCM"),
			ActorEmail:    getString(payload, "actorEmail"),
			Reason:        getString(payload, "reason"),
			ReconnectURL:  fmt.Sprintf("%s/integrations", r.webURL),
		})
		return &ResolvedEmail{
			From:    fromSecurity,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventBillingSubscriptionCancelled:
		subj, body := templates.RenderSubscriptionCancelled(templates.SubscriptionCancelledDetails{
			SubscriberName: getStringDefault(payload, "recipientName", "there"),
			OrgName:        getStringDefault(payload, "organizationName", "your workspace"),
			PlanTier:       getStringDefault(payload, "planTier", "Pro"),
			EffectiveDate:  time.Now().UTC(),
			Reason:         getString(payload, "reason"),
			BillingURL:     fmt.Sprintf("%s/billing", r.webURL),
		})
		return &ResolvedEmail{
			From:    fromBilling,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventBillingRefundIssued:
		subj, body := templates.RenderRefundIssued(templates.RefundIssuedDetails{
			SubscriberName:  getStringDefault(payload, "recipientName", "there"),
			OrgName:         getStringDefault(payload, "organizationName", "your workspace"),
			AmountFormatted: getString(payload, "amountFormatted"),
			PaymentID:       getString(payload, "paymentId"),
			OrderID:         getString(payload, "orderId"),
			Reason:          getString(payload, "reason"),
			BillingURL:      fmt.Sprintf("%s/billing", r.webURL),
		})
		return &ResolvedEmail{
			From:    fromBilling,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventBillingLicenseExpiring:
		days := getInt(payload, "daysRemaining")
		if days <= 0 {
			days = 7
		}
		subj, body := templates.RenderLicenseExpiring(templates.LicenseExpiringDetails{
			RecipientName: getStringDefault(payload, "recipientName", "there"),
			OrgName:       getStringDefault(payload, "organizationName", "your workspace"),
			PlanTier:      getStringDefault(payload, "planTier", "Enterprise"),
			DaysRemaining: days,
			ExpiresAt:     time.Now().UTC().AddDate(0, 0, days),
			RenewalURL:    fmt.Sprintf("%s/settings/subscription", r.webURL),
		})
		return &ResolvedEmail{
			From:    fromBilling,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventBillingSeatReclaimed:
		days := getInt(payload, "inactivityDays")
		if days <= 0 {
			days = 30
		}
		subj, body := templates.RenderSeatReclaimed(templates.SeatReclaimedDetails{
			RecipientName:  getStringDefault(payload, "recipientName", "there"),
			OrgName:        getStringDefault(payload, "organizationName", "your workspace"),
			InactivityDays: days,
			SeatsURL:       fmt.Sprintf("%s/settings/subscription", r.webURL),
		})
		return &ResolvedEmail{
			From:    fromBilling,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventOrgWorkspaceDeleted:
		subj, body := templates.RenderWorkspaceDeleted(templates.WorkspaceDeletedDetails{
			RecipientName: getStringDefault(payload, "recipientName", "there"),
			OrgName:       getStringDefault(payload, "organizationName", "your workspace"),
			ActorEmail:    getString(payload, "actorEmail"),
			DeletedAt:     time.Now().UTC(),
		})
		return &ResolvedEmail{
			From:    fromSecurity,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventComplianceDataExportReady:
		subj, body := templates.RenderDataExportReady(templates.DataExportReadyDetails{
			RecipientName: getStringDefault(payload, "recipientName", "there"),
			OrgName:       getStringDefault(payload, "organizationName", "your workspace"),
			ExportType:    getStringDefault(payload, "exportType", "Audit Export"),
			RecordCount:   getInt(payload, "recordCount"),
			DownloadURL:   getStringDefault(payload, "downloadUrl", fmt.Sprintf("%s/organization/audit-logs", r.webURL)),
			ExpiresAt:     time.Now().UTC().Add(24 * time.Hour),
		})
		return &ResolvedEmail{
			From:    fromDefault,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventOrgMemberRemoved:
		org := getStringDefault(payload, "organizationName", "your workspace")
		subj, body := templates.RenderRoleOrMembershipChanged(templates.RoleOrMembershipChangedDetails{
			RecipientName: getStringDefault(payload, "recipientName", "there"),
			OrgName:       org,
			Action:        "Removed from workspace",
			PreviousRole:  getString(payload, "previousRole"),
			ActorEmail:    getString(payload, "actorEmail"),
			SettingsURL:   r.webURL + "/organization/general",
		})
		return &ResolvedEmail{
			From:    fromSecurity,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventOrgRoleChanged:
		org := getStringDefault(payload, "organizationName", "your workspace")
		subj, body := templates.RenderRoleOrMembershipChanged(templates.RoleOrMembershipChangedDetails{
			RecipientName: getStringDefault(payload, "recipientName", "there"),
			OrgName:       org,
			Action:        "Role permissions updated",
			PreviousRole:  getString(payload, "previousRole"),
			NewRole:       getString(payload, "newRole"),
			ActorEmail:    getString(payload, "actorEmail"),
			SettingsURL:   r.webURL + "/organization/general",
		})
		return &ResolvedEmail{
			From:    fromSecurity,
			Subject: subj,
			HTML:    body,
			ReplyTo: replyTo,
		}

	case catalog.EventIDERulesSynced:
		repo := getStringDefault(payload, "repoName", "your repository")
		count := getInt(payload, "rulesCount")
		title := "IDE rules synced"
		bodyHTML := fmt.Sprintf("<p>%d rules synced successfully from <strong>%s</strong>.</p>", count, html.EscapeString(repo))
		return &ResolvedEmail{
			From:    fromDefault,
			Subject: fmt.Sprintf("[%s] IDE rules synced", repo),
			HTML:    templates.RenderBrandLayout("IDE rules synced", title, bodyHTML, "View Rules", r.webURL+"/library/drixy-rules"),
			ReplyTo: replyTo,
		}

	case catalog.EventIDERulesSyncFailed:
		repo := getStringDefault(payload, "repoName", "your repository")
		reason := getStringDefault(payload, "reason", "sync timeout")
		title := "IDE rule sync failed"
		bodyHTML := fmt.Sprintf("<p>Drixy could not sync rules from <strong>%s</strong>: %s.</p>", html.EscapeString(repo), html.EscapeString(reason))
		return &ResolvedEmail{
			From:    fromDefault,
			Subject: fmt.Sprintf("[%s] IDE rule sync failed", repo),
			HTML:    templates.RenderBrandLayout("Rule sync failed", title, bodyHTML, "Inspect Logs", r.webURL+"/settings/rules"),
			ReplyTo: replyTo,
		}

	default:
		title := string(event)
		if def, ok := catalog.EventDefaultsMap[event]; ok {
			title = def.Label
		}
		bodyHTML := fmt.Sprintf("<p>New notification event: %s</p>", string(event))
		return &ResolvedEmail{
			From:    fromDefault,
			Subject: "ScanDrix Notification: " + title,
			HTML:    templates.RenderBrandLayout("System notification", title, bodyHTML, "Open Dashboard", r.webURL),
			ReplyTo: replyTo,
		}
	}
}

func getStrings(m map[string]interface{}, key string) []string {
	var result []string
	if raw, ok := m[key].([]interface{}); ok {
		for _, item := range raw {
			if s, ok := item.(string); ok {
				result = append(result, s)
			}
		}
	} else if raw, ok := m[key].([]string); ok {
		return raw
	}
	return result
}
