package crypto

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
)

// BuildCustomConnectionHeaders decrypts stored custom MCP headers and auth payloads
// into outbound HTTP headers. Fails closed if encrypted payloads cannot be decrypted.
func BuildCustomConnectionHeaders(
	decryptFn func(string) (string, error),
	authType string,
	authEnc *string,
	headersEnc *string,
) (map[string]string, error) {
	return BuildCustomConnectionHeadersWithDecrypters(decryptFn, decryptFn, authType, authEnc, headersEnc)
}

// BuildCustomConnectionHeadersWithDecrypters decrypts stored custom MCP auth and headers payloads
// using separate purpose-bound decrypters. Fails closed if encrypted payloads cannot be decrypted.
func BuildCustomConnectionHeadersWithDecrypters(
	decryptAuthFn func(string) (string, error),
	decryptHeadersFn func(string) (string, error),
	authType string,
	authEnc *string,
	headersEnc *string,
) (map[string]string, error) {
	if (headersEnc != nil && *headersEnc != "" && decryptHeadersFn == nil) ||
		(authEnc != nil && *authEnc != "" && decryptAuthFn == nil) {
		return nil, errors.New("decryptor unavailable for custom integration credentials")
	}

	headers := make(map[string]string)

	if headersEnc != nil && *headersEnc != "" {
		decrypted, err := decryptHeadersFn(*headersEnc)
		if err != nil {
			return nil, fmt.Errorf("failed decrypting custom headers: %w", err)
		}
		var customHeaders map[string]string
		if err := json.Unmarshal([]byte(decrypted), &customHeaders); err != nil {
			return nil, fmt.Errorf("failed decoding custom headers: %w", err)
		}
		for k, v := range customHeaders {
			headers[k] = v
		}
	}

	if authEnc != nil && *authEnc != "" {
		decrypted, err := decryptAuthFn(*authEnc)
		if err != nil {
			return nil, fmt.Errorf("failed decrypting custom auth credentials: %w", err)
		}
		var authPayload map[string]any
		if err := json.Unmarshal([]byte(decrypted), &authPayload); err != nil {
			return nil, fmt.Errorf("failed decoding custom auth credentials: %w", err)
		}
		switch authType {
		case "bearer_token":
			if token, ok := authPayload["bearerToken"].(string); ok && token != "" {
				headers["Authorization"] = fmt.Sprintf("Bearer %s", token)
			}
		case "api_key":
			headerName, _ := authPayload["apiKeyHeader"].(string)
			keyVal, _ := authPayload["apiKey"].(string)
			if headerName == "" {
				headerName = "X-Api-Key"
			}
			if keyVal != "" {
				headers[headerName] = keyVal
			}
		case "basic":
			user, _ := authPayload["basicUser"].(string)
			pass, _ := authPayload["basicPassword"].(string)
			if user != "" || pass != "" {
				creds := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("%s:%s", user, pass)))
				headers["Authorization"] = fmt.Sprintf("Basic %s", creds)
			}
		}
	}

	return headers, nil
}
