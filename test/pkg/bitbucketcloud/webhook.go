package bitbucketcloud

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/go-github/v93/github"
	"gotest.tools/v3/assert"
)

func GenerateHMAC(payload []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func BuildWebhookPayload(workspace, repo, repoURL, commitSHA, authorAccountID, authorNickname string) []byte {
	return BuildWebhookPayloadWithPR(workspace, repo, repoURL, commitSHA, 1, authorAccountID, authorNickname)
}

func BuildWebhookPayloadWithPR(workspace, repo, repoURL, commitSHA string, prNumber int, authorAccountID, authorNickname string) []byte {
	if authorAccountID == "" {
		authorAccountID = "test-account-id"
	}
	if authorNickname == "" {
		authorNickname = "testuser"
	}
	payload := map[string]any{
		"repository": map[string]any{
			"workspace": map[string]any{
				"slug": workspace,
			},
			"full_name": fmt.Sprintf("%s/%s", workspace, repo),
			"links": map[string]any{
				"html": map[string]any{
					"href": repoURL,
				},
			},
		},
		"pullrequest": map[string]any{
			"id":    prNumber,
			"title": "Test PR",
			"source": map[string]any{
				"branch": map[string]any{
					"name": "test-branch",
				},
				"commit": map[string]any{
					"hash": commitSHA,
				},
				"repository": map[string]any{
					"full_name": fmt.Sprintf("%s/%s", workspace, repo),
					"links": map[string]any{
						"html": map[string]any{
							"href": repoURL,
						},
					},
				},
			},
			"destination": map[string]any{
				"branch": map[string]any{
					"name": "main",
				},
				"commit": map[string]any{
					"hash": "def456",
				},
			},
			"author": map[string]any{
				"account_id":   authorAccountID,
				"nickname":     authorNickname,
				"display_name": "Test User",
			},
		},
		"actor": map[string]any{
			"account_id": authorAccountID,
			"nickname":   authorNickname,
		},
	}

	b, err := json.Marshal(payload)
	if err != nil {
		panic(fmt.Sprintf("failed to marshal webhook payload: %v", err))
	}
	return b
}

func SendWebhook(ctx context.Context, t *testing.T, elURL string, payload []byte, signature, eventType string) (*http.Response, error) {
	t.Helper()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, elURL, bytes.NewBuffer(payload))
	assert.NilError(t, err)

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Event-Key", eventType)

	if signature != "" {
		req.Header.Set(github.SHA256SignatureHeader, signature)
	}

	client := &http.Client{Timeout: 10 * time.Second}
	return client.Do(req)
}
