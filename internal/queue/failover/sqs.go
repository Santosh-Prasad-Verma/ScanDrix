package failover

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

const (
	// Keep well below SQS's 256 KiB item limit after form/base64 overhead.
	sqsCompressThresholdBytes = 180 * 1024
	sqsMaxDecompressedBytes   = 5 * 1024 * 1024
)

// SQSConfig holds connection & AWS SigV4 parameters for Amazon SQS / LocalStack.
type SQSConfig struct {
	QueueURL        string
	Endpoint        string
	Region          string
	AccessKeyID     string
	SecretAccessKey string
	HTTPClient      *http.Client
}

// SQSMessage represents a single message received from SQS.
type SQSMessage struct {
	MessageID     string
	ReceiptHandle string
	Body          string
	Attributes    map[string]string
}

// SQSClient speaks the AWS SQS Query API (with optional AWS SigV4 signing)
// and transparently decodes both real AWS XML responses and LocalStack JSON.
type SQSClient struct {
	httpClient      *http.Client
	endpoint        string
	region          string
	accessKeyID     string
	secretAccessKey string
	signer          *v4.Signer
}

// NewSQSClient initializes a reusable SQS HTTP client.
// When accessKeyID & secretAccessKey are non-empty, outgoing requests are signed with AWS SigV4.
func NewSQSClient(endpoint, region, accessKeyID, secretAccessKey string, httpClient *http.Client) *SQSClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	return &SQSClient{
		httpClient:      httpClient,
		endpoint:        strings.TrimRight(strings.TrimSpace(endpoint), "/"),
		region:          strings.TrimSpace(region),
		accessKeyID:     strings.TrimSpace(accessKeyID),
		secretAccessKey: strings.TrimSpace(secretAccessKey),
		signer:          v4.NewSigner(),
	}
}

// ResolveTargetURL overrides the scheme and host of queueURL with endpoint when configured.
func (c *SQSClient) ResolveTargetURL(queueURL string) string {
	if c.endpoint == "" {
		return queueURL
	}
	parsedEndpoint, err := url.Parse(c.endpoint)
	if err != nil || parsedEndpoint.Host == "" {
		return queueURL
	}
	parsedQueue, err := url.Parse(queueURL)
	if err != nil {
		return queueURL
	}
	parsedQueue.Scheme = parsedEndpoint.Scheme
	parsedQueue.Host = parsedEndpoint.Host
	return parsedQueue.String()
}

func isFIFOQueueURL(queueURL string) bool {
	base := strings.SplitN(strings.TrimSpace(queueURL), "?", 2)[0]
	return strings.HasSuffix(strings.ToLower(base), ".fifo")
}

func inferSQSRegion(queueURL, fallback string) string {
	if u, err := url.Parse(queueURL); err == nil {
		parts := strings.Split(strings.ToLower(u.Hostname()), ".")
		// e.g. sqs.ap-south-1.amazonaws.com
		if len(parts) >= 4 && parts[0] == "sqs" {
			return parts[1]
		}
	}
	if strings.TrimSpace(fallback) != "" {
		return strings.TrimSpace(fallback)
	}
	return "us-east-1"
}

func (c *SQSClient) doSignedForm(ctx context.Context, queueURL string, form url.Values) ([]byte, error) {
	encoded := form.Encode()
	targetURL := c.ResolveTargetURL(queueURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, strings.NewReader(encoded))
	if err != nil {
		return nil, fmt.Errorf("create sqs request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	if c.accessKeyID != "" && c.secretAccessKey != "" {
		sum := sha256.Sum256([]byte(encoded))
		payloadHash := hex.EncodeToString(sum[:])
		creds := aws.Credentials{
			AccessKeyID:     c.accessKeyID,
			SecretAccessKey: c.secretAccessKey,
		}
		region := inferSQSRegion(targetURL, c.region)
		if err := c.signer.SignHTTP(ctx, creds, req, payloadHash, "sqs", region, time.Now().UTC()); err != nil {
			return nil, fmt.Errorf("sign sqs request: %w", err)
		}
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	bodyBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, sqsMaxDecompressedBytes))
	if readErr != nil {
		return nil, fmt.Errorf("read sqs response: %w", readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("sqs %s rejected (HTTP %d): %s", form.Get("Action"), resp.StatusCode, strings.TrimSpace(string(bodyBytes)))
	}
	return bodyBytes, nil
}

// SendMessage enqueues a message onto an SQS (standard or FIFO) queue.
func (c *SQSClient) SendMessage(ctx context.Context, queueURL, body, groupID, dedupID string, attrs map[string]string) error {
	return c.SendMessageWithDelay(ctx, queueURL, body, groupID, dedupID, attrs, 0)
}

// SendMessageWithDelay enqueues a message onto an SQS queue with clamped delaySeconds [0, 900].
// Standard SQS queues use the DelaySeconds API parameter; FIFO queues reject per-message DelaySeconds
// at the AWS API boundary, so FIFO carries RequestedDelaySeconds cleanly in MessageAttributes instead.
func (c *SQSClient) SendMessageWithDelay(ctx context.Context, queueURL, body, groupID, dedupID string, attrs map[string]string, delaySeconds int) error {
	if strings.TrimSpace(queueURL) == "" {
		return fmt.Errorf("sqs queue URL is empty")
	}
	if delaySeconds < 0 {
		delaySeconds = 0
	} else if delaySeconds > 900 {
		delaySeconds = 900
	}

	payloadBody := body
	if len(payloadBody) > sqsCompressThresholdBytes {
		var buf bytes.Buffer
		gw := gzip.NewWriter(&buf)
		if _, err := gw.Write([]byte(payloadBody)); err != nil {
			return fmt.Errorf("gzip compress sqs payload: %w", err)
		}
		if err := gw.Close(); err != nil {
			return fmt.Errorf("gzip close sqs payload: %w", err)
		}
		payloadBody = base64.StdEncoding.EncodeToString(buf.Bytes())
		copied := make(map[string]string, len(attrs)+1)
		for k, v := range attrs {
			copied[k] = v
		}
		copied["IsCompressed"] = "true"
		attrs = copied
	}

	form := url.Values{}
	form.Set("Action", "SendMessage")
	form.Set("MessageBody", payloadBody)
	form.Set("Version", "2012-11-05")

	if isFIFOQueueURL(queueURL) {
		if strings.TrimSpace(groupID) == "" {
			groupID = "scandrix-default"
		}
		if strings.TrimSpace(dedupID) == "" {
			sum := sha256.Sum256([]byte(payloadBody))
			dedupID = hex.EncodeToString(sum[:16])
		}
		form.Set("MessageGroupId", groupID)
		form.Set("MessageDeduplicationId", dedupID)
		if delaySeconds > 0 {
			copied := make(map[string]string, len(attrs)+1)
			for k, v := range attrs {
				copied[k] = v
			}
			copied["RequestedDelaySeconds"] = strconv.Itoa(delaySeconds)
			attrs = copied
		}
	} else if delaySeconds > 0 {
		form.Set("DelaySeconds", strconv.Itoa(delaySeconds))
	}

	if len(attrs) > 0 {
		keys := make([]string, 0, len(attrs))
		for k := range attrs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		idx := 1
		for _, k := range keys {
			v := strings.TrimSpace(attrs[k])
			if v == "" {
				continue
			}
			prefix := fmt.Sprintf("MessageAttribute.%d", idx)
			form.Set(prefix+".Name", k)
			form.Set(prefix+".Value.DataType", "String")
			form.Set(prefix+".Value.StringValue", v)
			idx++
		}
	}

	_, err := c.doSignedForm(ctx, queueURL, form)
	return err
}

// ReceiveMessages polls up to maxMessages with optional SQS long polling.
func (c *SQSClient) ReceiveMessages(ctx context.Context, queueURL string, maxMessages, waitTimeSeconds int32) ([]SQSMessage, error) {
	if maxMessages <= 0 {
		maxMessages = 10
	}
	if waitTimeSeconds < 0 {
		waitTimeSeconds = 0
	}

	form := url.Values{}
	form.Set("Action", "ReceiveMessage")
	form.Set("MaxNumberOfMessages", fmt.Sprintf("%d", maxMessages))
	form.Set("WaitTimeSeconds", fmt.Sprintf("%d", waitTimeSeconds))
	form.Set("AttributeName.1", "All")
	form.Set("MessageAttributeName.1", "All")
	form.Set("Version", "2012-11-05")

	bodyBytes, err := c.doSignedForm(ctx, queueURL, form)
	if err != nil {
		return nil, err
	}
	return ParseSQSReceiveResponse(bodyBytes)
}

// DeleteMessage acknowledges and deletes a processed SQS message.
func (c *SQSClient) DeleteMessage(ctx context.Context, queueURL, receiptHandle string) error {
	form := url.Values{}
	form.Set("Action", "DeleteMessage")
	form.Set("ReceiptHandle", receiptHandle)
	form.Set("Version", "2012-11-05")

	_, err := c.doSignedForm(ctx, queueURL, form)
	return err
}

// ChangeMessageVisibility extends or updates the in-flight visibility timeout for an SQS message.
func (c *SQSClient) ChangeMessageVisibility(ctx context.Context, queueURL, receiptHandle string, visibilityTimeoutSeconds int) error {
	if visibilityTimeoutSeconds < 0 {
		visibilityTimeoutSeconds = 0
	} else if visibilityTimeoutSeconds > 43200 {
		visibilityTimeoutSeconds = 43200
	}
	form := url.Values{}
	form.Set("Action", "ChangeMessageVisibility")
	form.Set("ReceiptHandle", receiptHandle)
	form.Set("VisibilityTimeout", strconv.Itoa(visibilityTimeoutSeconds))
	form.Set("Version", "2012-11-05")

	_, err := c.doSignedForm(ctx, queueURL, form)
	return err
}

// DecodeSQSMessageBody transparently decompresses gzip+base64 SQS bodies.
func DecodeSQSMessageBody(body string, attrs map[string]string) ([]byte, error) {
	trimmed := strings.TrimSpace(body)
	isCompressed := false
	if attrs != nil {
		isCompressed = strings.EqualFold(attrs["IsCompressed"], "true")
	}
	if isCompressed || strings.HasPrefix(trimmed, "H4sI") {
		if len(trimmed) > 8*1024*1024 {
			return nil, fmt.Errorf("compressed SQS body exceeds maximum size")
		}
		decoded, err := base64.StdEncoding.DecodeString(trimmed)
		if err != nil {
			return nil, fmt.Errorf("base64 decode: %w", err)
		}
		gz, err := gzip.NewReader(bytes.NewReader(decoded))
		if err != nil {
			return nil, fmt.Errorf("gzip reader: %w", err)
		}
		defer gz.Close()

		decompressed, err := io.ReadAll(io.LimitReader(gz, sqsMaxDecompressedBytes+1))
		if err != nil {
			return nil, fmt.Errorf("gzip decompress: %w", err)
		}
		if len(decompressed) > sqsMaxDecompressedBytes {
			return nil, fmt.Errorf("decompressed SQS body exceeds limit (%d bytes)", sqsMaxDecompressedBytes)
		}
		return decompressed, nil
	}
	return []byte(body), nil
}

// ParseSQSReceiveResponse supports both AWS Query XML and LocalStack JSON formats.
func ParseSQSReceiveResponse(data []byte) ([]SQSMessage, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, nil
	}

	if trimmed[0] == '<' {
		var xmlParsed struct {
			XMLName xml.Name `xml:"ReceiveMessageResponse"`
			Result  struct {
				Messages []struct {
					MessageId     string `xml:"MessageId"`
					ReceiptHandle string `xml:"ReceiptHandle"`
					Body          string `xml:"Body"`
					Attributes    []struct {
						Name  string `xml:"Name"`
						Value struct {
							StringValue string `xml:"StringValue"`
						} `xml:"Value"`
					} `xml:"MessageAttribute"`
				} `xml:"Message"`
			} `xml:"ReceiveMessageResult"`
		}
		if err := xml.Unmarshal(trimmed, &xmlParsed); err != nil {
			return nil, fmt.Errorf("parse sqs xml receive response: %w", err)
		}
		out := make([]SQSMessage, 0, len(xmlParsed.Result.Messages))
		for _, m := range xmlParsed.Result.Messages {
			attrs := make(map[string]string, len(m.Attributes))
			for _, a := range m.Attributes {
				attrs[a.Name] = a.Value.StringValue
			}
			out = append(out, SQSMessage{
				MessageID:     m.MessageId,
				ReceiptHandle: m.ReceiptHandle,
				Body:          m.Body,
				Attributes:    attrs,
			})
		}
		return out, nil
	}

	var localStackJSON struct {
		ReceiveMessageResponse struct {
			ReceiveMessageResult struct {
				Messages []struct {
					MessageId         string `json:"MessageId"`
					ReceiptHandle     string `json:"ReceiptHandle"`
					Body              string `json:"Body"`
					MessageAttributes map[string]struct {
						StringValue string `json:"StringValue"`
					} `json:"MessageAttributes"`
				} `json:"messages"`
			} `json:"ReceiveMessageResult"`
		} `json:"ReceiveMessageResponse"`
		Messages []struct {
			MessageId         string `json:"MessageId"`
			ReceiptHandle     string `json:"ReceiptHandle"`
			Body              string `json:"Body"`
			MessageAttributes map[string]struct {
				StringValue string `json:"StringValue"`
			} `json:"MessageAttributes"`
		} `json:"Messages"`
	}
	if err := json.Unmarshal(trimmed, &localStackJSON); err != nil {
		return nil, fmt.Errorf("parse sqs json receive response: %w", err)
	}
	rawList := localStackJSON.ReceiveMessageResponse.ReceiveMessageResult.Messages
	if len(rawList) == 0 {
		rawList = localStackJSON.Messages
	}
	out := make([]SQSMessage, 0, len(rawList))
	for _, m := range rawList {
		attrs := make(map[string]string, len(m.MessageAttributes))
		for k, v := range m.MessageAttributes {
			attrs[k] = v.StringValue
		}
		out = append(out, SQSMessage{
			MessageID:     m.MessageId,
			ReceiptHandle: m.ReceiptHandle,
			Body:          m.Body,
			Attributes:    attrs,
		})
	}
	return out, nil
}

// SQSProvider publishes wrapped Envelopes onto AWS SQS FIFO as Fallback #2.
type SQSProvider struct {
	queueURL string
	client   *SQSClient
}

// NewSQSProvider builds an AWS SQS FIFO failover Provider. Returns nil if queueURL is empty.
func NewSQSProvider(cfg SQSConfig) *SQSProvider {
	qURL := strings.TrimSpace(cfg.QueueURL)
	if qURL == "" {
		return nil
	}
	return &SQSProvider{
		queueURL: qURL,
		client:   NewSQSClient(cfg.Endpoint, cfg.Region, cfg.AccessKeyID, cfg.SecretAccessKey, cfg.HTTPClient),
	}
}

func (p *SQSProvider) Name() string {
	return "aws_sqs_fifo"
}

func (p *SQSProvider) Client() *SQSClient {
	return p.client
}

func (p *SQSProvider) QueueURL() string {
	return p.queueURL
}

func (p *SQSProvider) Publish(ctx context.Context, env Envelope) error {
	raw, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("marshal sqs envelope: %w", err)
	}
	attrs := map[string]string{
		"Topic":       env.Topic,
		"EnvelopeId":  env.ID,
		"WorkspaceId": env.WorkspaceID,
		"EventType":   env.Topic,
		"DeliveryId":  env.ID,
	}
	if env.Exchange != "" {
		attrs["Exchange"] = env.Exchange
	}
	delaySeconds := clampDelaySeconds(env.DelayMs, 900)
	return p.client.SendMessageWithDelay(ctx, p.queueURL, string(raw), env.MessageGroupID(), env.ID, attrs, delaySeconds)
}

func clampDelaySeconds(delayMs int64, maxSeconds int) int {
	if delayMs <= 0 {
		return 0
	}
	secs := int((delayMs + 999) / 1000)
	if secs > maxSeconds {
		return maxSeconds
	}
	return secs
}

// SQSPoller polls an SQS queue (typically SQS_FALLBACK_QUEUE_URL) with bounded concurrency,
// automatic visibility-extension heartbeats, and deletes messages only after handler returns nil.
type SQSPoller struct {
	client            *SQSClient
	queueURL          string
	defaultTopic      string
	handler           EnvelopeHandler
	pollInterval      time.Duration
	visibilityTimeout time.Duration
	heartbeatInterval time.Duration
	maxConcurrency    int
	logger            *slog.Logger
	stopCh            chan struct{}
	stopOnce          sync.Once
	wg                sync.WaitGroup
}

// NewSQSPoller creates a worker poller for fallback SQS FIFO queues.
func NewSQSPoller(client *SQSClient, queueURL, defaultTopic string, handler EnvelopeHandler, logger *slog.Logger) *SQSPoller {
	if logger == nil {
		logger = slog.Default()
	}
	return &SQSPoller{
		client:            client,
		queueURL:          strings.TrimSpace(queueURL),
		defaultTopic:      strings.TrimSpace(defaultTopic),
		handler:           handler,
		pollInterval:      1 * time.Second,
		visibilityTimeout: 60 * time.Second,
		maxConcurrency:    4,
		logger:            logger,
		stopCh:            make(chan struct{}),
	}
}

func (p *SQSPoller) effectiveVisibility() (timeout time.Duration, heartbeat time.Duration) {
	timeout = p.visibilityTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	heartbeat = p.heartbeatInterval
	if heartbeat <= 0 {
		heartbeat = timeout / 3
	}
	if heartbeat <= 0 {
		heartbeat = 1 * time.Second
	}
	return timeout, heartbeat
}

func (p *SQSPoller) processMessage(ctx context.Context, msg SQSMessage) {
	rawBody, decErr := DecodeSQSMessageBody(msg.Body, msg.Attributes)
	if decErr != nil {
		p.logger.Error("Failed decoding SQS fallback message body", "msg_id", msg.MessageID, "error", decErr)
		return
	}
	if len(bytes.TrimSpace(rawBody)) == 0 {
		p.logger.Warn("Dropping empty SQS fallback payload", "msg_id", msg.MessageID)
		_ = p.client.DeleteMessage(ctx, p.queueURL, msg.ReceiptHandle)
		return
	}
	topic := p.defaultTopic
	if t := strings.TrimSpace(msg.Attributes["Topic"]); t != "" {
		topic = t
	}
	env, unwrapped := UnwrapEnvelope(rawBody, topic)
	if len(bytes.TrimSpace(env.Payload)) == 0 {
		p.logger.Warn("Dropping empty unwrapped SQS fallback payload", "msg_id", msg.MessageID, "unwrapped", unwrapped)
		_ = p.client.DeleteMessage(ctx, p.queueURL, msg.ReceiptHandle)
		return
	}

	// Enforce requested FIFO delay if the message was delivered prematurely before its target delay elapsed.
	if env.DelayMs > 0 && !env.CreatedAt.IsZero() {
		remaining := time.Until(env.CreatedAt.Add(time.Duration(env.DelayMs) * time.Millisecond))
		if remaining > time.Second {
			visSecs := int((remaining.Seconds()) + 0.999)
			if visSecs > 900 {
				visSecs = 900
			}
			_ = p.client.ChangeMessageVisibility(ctx, p.queueURL, msg.ReceiptHandle, visSecs)
			return
		}
	}

	visTimeout, hbInterval := p.effectiveVisibility()
	visSecs := int(visTimeout.Seconds())
	if visSecs < 1 {
		visSecs = 60
	}

	hbCtx, stopHB := context.WithCancel(ctx)
	var hbWG sync.WaitGroup
	if msg.ReceiptHandle != "" {
		hbWG.Add(1)
		go func() {
			defer hbWG.Done()
			ticker := time.NewTicker(hbInterval)
			defer ticker.Stop()
			for {
				select {
				case <-hbCtx.Done():
					return
				case <-p.stopCh:
					return
				case <-ticker.C:
					if hbErr := p.client.ChangeMessageVisibility(hbCtx, p.queueURL, msg.ReceiptHandle, visSecs); hbErr != nil && !errors.Is(hbErr, context.Canceled) {
						p.logger.Warn("Failed extending SQS message visibility timeout", "msg_id", msg.MessageID, "error", hbErr)
					}
				}
			}
		}()
	}

	handleErr := p.handler(ctx, env)
	stopHB()
	hbWG.Wait()

	if handleErr != nil {
		p.logger.Error("Failed handling SQS fallback envelope; leaving for retry", "msg_id", msg.MessageID, "topic", env.Topic, "error", handleErr)
		return
	}
	if delErr := p.client.DeleteMessage(ctx, p.queueURL, msg.ReceiptHandle); delErr != nil {
		p.logger.Warn("Failed deleting processed SQS fallback message", "msg_id", msg.MessageID, "error", delErr)
	}
}

func (p *SQSPoller) Start(ctx context.Context) {
	if p == nil || p.client == nil || p.queueURL == "" || p.handler == nil {
		return
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		p.logger.Info("Starting AWS SQS FIFO fallback worker poller", "queue", p.queueURL)

		backoff := p.pollInterval
		const maxBackoff = 30 * time.Second
		concurrency := p.maxConcurrency
		if concurrency <= 0 {
			concurrency = 4
		}

		for {
			select {
			case <-ctx.Done():
				return
			case <-p.stopCh:
				return
			default:
			}

			msgs, err := p.client.ReceiveMessages(ctx, p.queueURL, 10, 5)
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					p.logger.Warn("SQS fallback receive error, backing off", "error", err, "retry_in", backoff.String())
				}
				select {
				case <-time.After(backoff):
				case <-ctx.Done():
					return
				case <-p.stopCh:
					return
				}
				if backoff < maxBackoff {
					backoff *= 2
					if backoff > maxBackoff {
						backoff = maxBackoff
					}
				}
				continue
			}
			backoff = p.pollInterval
			if len(msgs) == 0 {
				continue
			}

			sem := make(chan struct{}, concurrency)
			var batchWG sync.WaitGroup
			for _, msg := range msgs {
				m := msg
				sem <- struct{}{}
				batchWG.Add(1)
				go func() {
					defer batchWG.Done()
					defer func() { <-sem }()
					p.processMessage(ctx, m)
				}()
			}
			batchWG.Wait()
		}
	}()
}

func (p *SQSPoller) Stop() {
	if p == nil {
		return
	}
	p.stopOnce.Do(func() {
		close(p.stopCh)
	})
	p.wg.Wait()
}
