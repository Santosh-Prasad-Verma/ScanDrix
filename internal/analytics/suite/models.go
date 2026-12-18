package suite

import (
	"time"

	"github.com/google/uuid"
)

// UnavailableReason identifies why a metric cannot be computed from real data.
type UnavailableReason string

const (
	ReasonNoDataSource    UnavailableReason = "no_data_source"
	ReasonNoFormula       UnavailableReason = "no_defined_formula"
	ReasonInsufficient    UnavailableReason = "insufficient_data"
)

// UnavailableMetric explains a null/absent metric without fabricating constants or zeros.
type UnavailableMetric struct {
	Metric string            `json:"metric"`
	Reason UnavailableReason `json:"reason"`
	Detail string            `json:"detail"`
}

// QueryFilter scopes analytics endpoints by UTC date range, optional repo, and optional author.
type QueryFilter struct {
	Start        time.Time
	End          time.Time
	RepositoryID *uuid.UUID
	Author       string
	Severity     string
	Status       string
	Mode         string
	Search       string
	Page         int
	Limit        int
}

// FilterOption lists active repositories and PR authors in the workspace for the Filters UI.
type FilterOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type FiltersResponse struct {
	Repositories []FilterOption `json:"repositories"`
	Authors      []string       `json:"authors"`
}

// WeeklySeverityPoint holds weekly comment counts broken down by severity.
type WeeklySeverityPoint struct {
	Week     string `json:"week"`
	Critical int    `json:"critical"`
	High     int    `json:"high"`
	Medium   int    `json:"medium"`
	Low      int    `json:"low"`
	Info     int    `json:"info"`
	Total    int    `json:"total"`
}

// DistributionBucket represents a count & percentage distribution slice.
type DistributionBucket struct {
	Name       string  `json:"name"`
	Count      int     `json:"count"`
	Percentage float64 `json:"percentage"`
}

// WeeklyCategoryPoint holds weekly comment counts per category.
type WeeklyCategoryPoint struct {
	Week       string         `json:"week"`
	Total      int            `json:"total"`
	Categories map[string]int `json:"categories"`
}

// PRReviewsSummaryResponse matches every KPI and chart card in PR reviews -> Summary.
type PRReviewsSummaryResponse struct {
	Start                      time.Time              `json:"start"`
	End                        time.Time              `json:"end"`
	ActiveRepositories         int                    `json:"activeRepositories"`
	MergedPullRequests         int                    `json:"mergedPullRequests"`
	AvgMergedPerUser           *float64               `json:"avgMergedPerUser"`
	ActiveUsersAssigned        int                    `json:"activeUsersAssigned"`
	ActiveUsersUnassigned      int                    `json:"activeUsersUnassigned"`
	ChatSessions               int                    `json:"chatSessions"`
	ChatMessages               int                    `json:"chatMessages"`
	MedianReadyToMergeMinutes  *float64               `json:"medianReadyToMergeMinutes"`
	MedianLastCommitMinutes    *float64               `json:"medianLastCommitMinutes"`
	ReviewerTimeSavedMinutes   *float64               `json:"reviewerTimeSavedMinutes"`
	ScanDrixCommentsPosted     int                    `json:"scanDrixCommentsPosted"`
	AcceptanceRate             *float64               `json:"acceptanceRate"`
	AvgCommentsPerPRByScanDrix *float64               `json:"avgCommentsPerPRByScanDrix"`
	AvgCommentsPerPRByHumans   *float64               `json:"avgCommentsPerPRByHumans"`
	AvgIterationsPerPR         *float64               `json:"avgIterationsPerPR"`
	ToolFindingsSAST           int                    `json:"toolFindingsSast"`
	ToolFindingsLinter         int                    `json:"toolFindingsLinter"`
	ToolFindingsOther          int                    `json:"toolFindingsOther"`
	PipelineFailures           int                    `json:"pipelineFailures"`
	CommentsBySeverityWeekly   []WeeklySeverityPoint  `json:"commentsBySeverityWeekly"`
	SeverityDistribution       []DistributionBucket   `json:"severityDistribution"`
	CommentsByCategoryWeekly   []WeeklyCategoryPoint  `json:"commentsByCategoryWeekly"`
	CategoryDistribution       []DistributionBucket   `json:"categoryDistribution"`
	CategoryNames              []string               `json:"categoryNames"`
	Unavailable                []UnavailableMetric    `json:"unavailable"`
}

// QualityRateRow reports comment counts and acceptance rates per severity or category.
type QualityRateRow struct {
	Key            string   `json:"key"`
	Total          int      `json:"total"`
	Accepted       int      `json:"accepted"`
	Ignored        int      `json:"ignored"`
	Open           int      `json:"open"`
	AcceptanceRate *float64 `json:"acceptanceRate"`
}

// QualityWeeklyRow tracks severity/category volumes across weeks.
type QualityWeeklyRow struct {
	Week           string   `json:"week"`
	Key            string   `json:"key"`
	Total          int      `json:"total"`
	Accepted       int      `json:"accepted"`
	AcceptanceRate *float64 `json:"acceptanceRate"`
}

// PRQualityMetricsResponse powers PR reviews -> Quality metrics.
type PRQualityMetricsResponse struct {
	Start                    time.Time           `json:"start"`
	End                      time.Time           `json:"end"`
	BySeverity               []QualityRateRow    `json:"bySeverity"`
	ByCategory               []QualityRateRow    `json:"byCategory"`
	WeeklyBySeverity         []QualityWeeklyRow  `json:"weeklyBySeverity"`
	WeeklyByCategory         []QualityWeeklyRow  `json:"weeklyByCategory"`
	Unavailable              []UnavailableMetric `json:"unavailable"`
}

// TimeMetricSeries represents one latency KPI + weekly trend chart in Time metrics.
type TimeMetricSeries struct {
	MedianMinutes *float64           `json:"medianMinutes"`
	P90Minutes    *float64           `json:"p90Minutes"`
	SampleCount   int                `json:"sampleCount"`
	Weekly        []WeeklyTimeBucket `json:"weekly"`
}

type WeeklyTimeBucket struct {
	Week          string   `json:"week"`
	MedianMinutes *float64 `json:"medianMinutes"`
	P90Minutes    *float64 `json:"p90Minutes"`
	SampleCount   int      `json:"sampleCount"`
}

// PRTimeMetricsResponse powers PR reviews -> Time metrics.
type PRTimeMetricsResponse struct {
	Start                   time.Time           `json:"start"`
	End                     time.Time           `json:"end"`
	TimeToMerge             TimeMetricSeries    `json:"timeToMerge"`
	TimeToLastHumanReview   TimeMetricSeries    `json:"timeToLastHumanReview"`
	TimeToLastCommit        TimeMetricSeries    `json:"timeToLastCommit"`
	TimeToFirstHumanReview  TimeMetricSeries    `json:"timeToFirstHumanReview"`
	Unavailable             []UnavailableMetric `json:"unavailable"`
}

type WeeklyCountPoint struct {
	Week  string `json:"week"`
	Count int    `json:"count"`
}

type MCPCoverageItem struct {
	Server      string  `json:"server"`
	PRCount     int     `json:"prCount"`
	CoveragePct float64 `json:"coveragePct"`
}

type NamedCountItem struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// PRKnowledgeBaseResponse powers PR reviews -> Knowledge base.
type PRKnowledgeBaseResponse struct {
	Start                           time.Time           `json:"start"`
	End                             time.Time           `json:"end"`
	PathInstructionsPRCoveragePct   *float64            `json:"pathInstructionsPrCoveragePct"`
	PathInstructionsTimesApplied    int                 `json:"pathInstructionsTimesApplied"`
	LearningsTotal                  int                 `json:"learningsTotal"`
	LearningsNew                    int                 `json:"learningsNew"`
	LearningsPRCoveragePct          *float64            `json:"learningsPrCoveragePct"`
	LearningsTimesApplied           int                 `json:"learningsTimesApplied"`
	KnowledgeReposConnected         int                 `json:"knowledgeReposConnected"`
	KnowledgeChunksIndexed          int                 `json:"knowledgeChunksIndexed"`
	WeeklyLearningsCreated          []WeeklyCountPoint  `json:"weeklyLearningsCreated"`
	WeeklyLearningsApplied          []WeeklyCountPoint  `json:"weeklyLearningsApplied"`
	PRCoverageByMCPServer           []MCPCoverageItem   `json:"prCoverageByMcpServer"`
	MCPToolUsage                    []NamedCountItem    `json:"mcpToolUsage"`
	ToolFindingsByToolName          []NamedCountItem    `json:"toolFindingsByToolName"`
	ToolFindingsBySeverity          []NamedCountItem    `json:"toolFindingsBySeverity"`
	Unavailable                     []UnavailableMetric `json:"unavailable"`
}

type WeeklyPRVolumePoint struct {
	Week    string `json:"week"`
	Created int    `json:"created"`
	Merged  int    `json:"merged"`
}

type WeeklyAvgCommentsPoint struct {
	Week                string   `json:"week"`
	AvgScanDrixComments *float64 `json:"avgScanDrixComments"`
	AvgHumanComments    *float64 `json:"avgHumanComments"`
}

type WeeklyAvgFloatPoint struct {
	Week  string   `json:"week"`
	Value *float64 `json:"value"`
}

type ActiveContributorRow struct {
	Username       string `json:"username"`
	PrimaryCount   int    `json:"primaryCount"`
	SecondaryCount int    `json:"secondaryCount"`
}

// PROrgTrendsResponse powers PR reviews -> Organization trends.
type PROrgTrendsResponse struct {
	Start                        time.Time                `json:"start"`
	End                          time.Time                `json:"end"`
	WeeklyPullRequests           []WeeklyPRVolumePoint    `json:"weeklyPullRequests"`
	WeeklyAvgCommentsPerPR       []WeeklyAvgCommentsPoint `json:"weeklyAvgCommentsPerPr"`
	WeeklyActiveUsers            []WeeklyCountPoint       `json:"weeklyActiveUsers"`
	WeeklyAvgPRsPerUser          []WeeklyAvgFloatPoint    `json:"weeklyAvgPrsPerUser"`
	WeeklyChatSessions           []WeeklyCountPoint       `json:"weeklyChatSessions"`
	WeeklyPipelineFailures       []WeeklyCountPoint       `json:"weeklyPipelineFailures"`
	MostActivePullRequestAuthors []ActiveContributorRow   `json:"mostActivePullRequestAuthors"`
	MostActivePullRequestReviews []ActiveContributorRow   `json:"mostActivePullRequestReviewers"`
	Unavailable                  []UnavailableMetric      `json:"unavailable"`
}

type WeeklyPreMergePoint struct {
	Week    string `json:"week"`
	Pass    int    `json:"pass"`
	Warn    int    `json:"warn"`
	Fail    int    `json:"fail"`
	Skipped int    `json:"skipped"`
}

type GateSummaryRow struct {
	GateName string `json:"gateName"`
	Mode     string `json:"mode"`
	Pass     int    `json:"pass"`
	Warn     int    `json:"warn"`
	Fail     int    `json:"fail"`
	Skipped  int    `json:"skipped"`
	Total    int    `json:"total"`
}

type PreMergeEvaluationRow struct {
	ID             string    `json:"id"`
	RepositoryID   string    `json:"repositoryId"`
	RepositoryName string    `json:"repositoryName"`
	PullNumber     int       `json:"pullNumber"`
	HeadSHA        string    `json:"headSha"`
	GateName       string    `json:"gateName"`
	Mode           string    `json:"mode"`
	Status         string    `json:"status"`
	Reason         string    `json:"reason"`
	OverrideStatus string    `json:"overrideStatus,omitempty"`
	OverrideActor  string    `json:"overrideActor,omitempty"`
	EvaluatedAt    time.Time `json:"evaluatedAt"`
}

// PreMergeChecksResponse powers PR reviews -> Pre-merge checks.
type PreMergeChecksResponse struct {
	Start         time.Time               `json:"start"`
	End           time.Time               `json:"end"`
	TotalChecks   int                     `json:"totalChecks"`
	PassCount     int                     `json:"passCount"`
	WarnCount     int                     `json:"warnCount"`
	FailCount     int                     `json:"failCount"`
	SkippedCount  int                     `json:"skippedCount"`
	OverrideCount int                     `json:"overrideCount"`
	PassRate      *float64                `json:"passRate"`
	Weekly        []WeeklyPreMergePoint   `json:"weekly"`
	ByGate        []GateSummaryRow        `json:"byGate"`
	Evaluations   []PreMergeEvaluationRow `json:"evaluations"`
	TotalRows     int                     `json:"totalRows"`
	Page          int                     `json:"page"`
	Limit         int                     `json:"limit"`
	Unavailable   []UnavailableMetric     `json:"unavailable"`
}

type ReviewDetailRow struct {
	ID              string     `json:"id"`
	RepositoryID    string     `json:"repositoryId"`
	RepositoryName  string     `json:"repositoryName"`
	PullNumber      int        `json:"pullNumber"`
	Title           string     `json:"title"`
	AuthorUsername  string     `json:"authorUsername"`
	State           string     `json:"state"`
	HeadSHA         string     `json:"headSha"`
	BaseSHA         string     `json:"baseSha"`
	FindingsCount   int        `json:"findingsCount"`
	CriticalCount   int        `json:"criticalCount"`
	HighCount       int        `json:"highCount"`
	MediumCount     int        `json:"mediumCount"`
	LowCount        int        `json:"lowCount"`
	ResolvedCount   int        `json:"resolvedCount"`
	GateFailures    int        `json:"gateFailures"`
	DurationSeconds *float64   `json:"durationSeconds"`
	CreatedAt       time.Time  `json:"createdAt"`
	CompletedAt     *time.Time `json:"completedAt"`
}

// ReviewDetailsResponse powers PR reviews -> Review details.
type ReviewDetailsResponse struct {
	Start              time.Time           `json:"start"`
	End                time.Time           `json:"end"`
	TotalReviews       int                 `json:"totalReviews"`
	CompletedReviews   int                 `json:"completedReviews"`
	FailedReviews      int                 `json:"failedReviews"`
	TotalFindings      int                 `json:"totalFindings"`
	MeanDurationSecs   *float64            `json:"meanDurationSeconds"`
	Reviews            []ReviewDetailRow   `json:"reviews"`
	TotalRows          int                 `json:"totalRows"`
	Page               int                 `json:"page"`
	Limit              int                 `json:"limit"`
	Unavailable        []UnavailableMetric `json:"unavailable"`
}

// IDECLIAnalyticsResponse powers top-tab IDE/CLI reviews.
type IDECLIAnalyticsResponse struct {
	Start             time.Time          `json:"start"`
	End               time.Time          `json:"end"`
	TotalCLIRuns      int                `json:"totalCliRuns"`
	TotalIDERuns      int                `json:"totalIdeRuns"`
	FilesAnalyzed     int                `json:"filesAnalyzed"`
	TotalFindings     int                `json:"totalFindings"`
	DismissedFindings int                `json:"dismissedFindings"`
	MeanDurationMs    *float64           `json:"meanDurationMs"`
	WeeklyRuns        []WeeklyCountPoint `json:"weeklyRuns"`
	BySeverity        []NamedCountItem   `json:"bySeverity"`
	RecentRuns        []IDECLIRunRow     `json:"recentRuns"`
	Unavailable       []UnavailableMetric `json:"unavailable"`
}

type IDECLIRunRow struct {
	ID            string    `json:"id"`
	Source        string    `json:"source"`
	Branch        string    `json:"branch"`
	UserEmail     string    `json:"userEmail"`
	Status        string    `json:"status"`
	FilesCount    int       `json:"filesCount"`
	FindingsCount int       `json:"findingsCount"`
	DurationMs    int64     `json:"durationMs"`
	CreatedAt     time.Time `json:"createdAt"`
}

// DomainAnalyticsResponse powers Secure / Triage / Slack Bot / Automations / Coding Agent analytics tabs.
type DomainAnalyticsResponse struct {
	Domain      string              `json:"domain"`
	Start       time.Time           `json:"start"`
	End         time.Time           `json:"end"`
	Metrics     []DomainMetricCard  `json:"metrics"`
	PrimarySeries []WeeklyCountPoint `json:"primarySeries"`
	PrimaryLabel  string             `json:"primaryLabel"`
	Breakdown     []NamedCountItem   `json:"breakdown"`
	BreakdownLabel string            `json:"breakdownLabel"`
	Items       []map[string]any    `json:"items"`
	Unavailable []UnavailableMetric `json:"unavailable"`
}

type DomainMetricCard struct {
	Key    string   `json:"key"`
	Label  string   `json:"label"`
	IntVal *int     `json:"intValue,omitempty"`
	PctVal *float64 `json:"pctValue,omitempty"`
	Unit   string   `json:"unit,omitempty"`
}
