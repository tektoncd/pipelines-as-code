package bitbucketcloud

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"testing"

	"github.com/google/go-github/v85/github"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/v1alpha1"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params/info"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params/settings"
	"go.uber.org/zap"
	zapobserver "go.uber.org/zap/zaptest/observer"
	"gotest.tools/v3/assert"
)

func TestParseBitbucketCloudURL(t *testing.T) {
	tests := []struct {
		name          string
		url           string
		wantWorkspace string
		wantRepo      string
		wantErr       bool
	}{
		{
			name:          "valid https URL",
			url:           "https://bitbucket.org/workspace/repository",
			wantWorkspace: "workspace",
			wantRepo:      "repository",
			wantErr:       false,
		},
		{
			name:          "valid https URL with trailing slash",
			url:           "https://bitbucket.org/workspace/repository/",
			wantWorkspace: "workspace",
			wantRepo:      "repository",
			wantErr:       false,
		},
		{
			name:          "valid https URL with .git suffix",
			url:           "https://bitbucket.org/workspace/repository.git",
			wantWorkspace: "workspace",
			wantRepo:      "repository",
			wantErr:       false,
		},
		{
			name:          "valid https URL with .git and trailing slash",
			url:           "https://bitbucket.org/workspace/repository.git/",
			wantWorkspace: "workspace",
			wantRepo:      "repository",
			wantErr:       false,
		},
		{
			name:          "valid http URL",
			url:           "http://bitbucket.org/workspace/repository",
			wantWorkspace: "workspace",
			wantRepo:      "repository",
			wantErr:       false,
		},
		{
			name:          "URL with extra path components (should only take first two)",
			url:           "https://bitbucket.org/workspace/repository/src/main",
			wantWorkspace: "workspace",
			wantRepo:      "repository",
			wantErr:       false,
		},
		{
			name:          "invalid URL - missing repository",
			url:           "https://bitbucket.org/workspace",
			wantWorkspace: "",
			wantRepo:      "",
			wantErr:       true,
		},
		{
			name:          "invalid URL - missing workspace and repository",
			url:           "https://bitbucket.org/",
			wantWorkspace: "",
			wantRepo:      "",
			wantErr:       true,
		},
		{
			name:          "invalid URL - not HTTP(S)",
			url:           "git@bitbucket.org:workspace/repository.git",
			wantWorkspace: "",
			wantRepo:      "",
			wantErr:       true,
		},
		{
			name:          "invalid URL - empty",
			url:           "",
			wantWorkspace: "",
			wantRepo:      "",
			wantErr:       true,
		},
		{
			name:          "empty workspace with double slash",
			url:           "https://bitbucket.org//repository",
			wantWorkspace: "",
			wantRepo:      "",
			wantErr:       true,
		},
		{
			name:          "empty repository with trailing slash only",
			url:           "https://bitbucket.org/workspace/",
			wantWorkspace: "",
			wantRepo:      "",
			wantErr:       true,
		},
		{
			name:          "percent-encoded workspace",
			url:           "https://bitbucket.org/my%20workspace/repository",
			wantWorkspace: "my workspace",
			wantRepo:      "repository",
			wantErr:       false,
		},
		{
			name:          "malformed URL with triple slash",
			url:           "https:///workspace/repository",
			wantWorkspace: "",
			wantRepo:      "",
			wantErr:       true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workspace, repo, err := parseBitbucketCloudURL(tt.url)

			if tt.wantErr {
				assert.Assert(t, err != nil, "expected error but got nil")
			} else {
				assert.NilError(t, err)
				assert.Equal(t, tt.wantWorkspace, workspace, "workspace mismatch")
				assert.Equal(t, tt.wantRepo, repo, "repository mismatch")
			}
		})
	}
}

func TestValidateRepositoryIdentity(t *testing.T) {
	tests := []struct {
		name        string
		repoURL     string
		eventOrg    string
		eventRepo   string
		wantErr     bool
		errContains string
		setup       func(t *testing.T)
	}{
		{
			name:        "matching workspace and repository",
			repoURL:     "https://bitbucket.org/my-workspace/my-repo",
			eventOrg:    "my-workspace",
			eventRepo:   "my-repo",
			wantErr:     false,
			errContains: "",
		},
		{
			name:        "case-insensitive workspace and repository match",
			repoURL:     "https://bitbucket.org/My-Workspace/My-Repo",
			eventOrg:    "my-workspace",
			eventRepo:   "my-repo",
			wantErr:     false,
			errContains: "",
		},
		{
			name:        "mismatched workspace",
			repoURL:     "https://bitbucket.org/expected-workspace/expected-repo",
			eventOrg:    "different-workspace",
			eventRepo:   "expected-repo",
			wantErr:     true,
			errContains: "workspace mismatch",
		},
		{
			name:        "mismatched repository",
			repoURL:     "https://bitbucket.org/expected-workspace/expected-repo",
			eventOrg:    "expected-workspace",
			eventRepo:   "different-repo",
			wantErr:     true,
			errContains: "repository mismatch",
		},
		{
			name:        "both workspace and repository mismatched",
			repoURL:     "https://bitbucket.org/expected-workspace/expected-repo",
			eventOrg:    "different-workspace",
			eventRepo:   "different-repo",
			wantErr:     true,
			errContains: "workspace mismatch",
		},
		{
			name:        "matching with trailing slash in URL",
			repoURL:     "https://bitbucket.org/my-workspace/my-repo/",
			eventOrg:    "my-workspace",
			eventRepo:   "my-repo",
			wantErr:     false,
			errContains: "",
		},
		{
			name:        "matching with .git suffix in URL",
			repoURL:     "https://bitbucket.org/my-workspace/my-repo.git",
			eventOrg:    "my-workspace",
			eventRepo:   "my-repo",
			wantErr:     false,
			errContains: "",
		},
		{
			name:        "invalid Repository CR URL",
			repoURL:     "https://bitbucket.org/workspace-only",
			eventOrg:    "workspace-only",
			eventRepo:   "some-repo",
			wantErr:     true,
			errContains: "failed to parse Repository CR URL",
		},
		{
			name:        "percent-encoded URL matching",
			repoURL:     "https://bitbucket.org/my%20workspace/my%20repo",
			eventOrg:    "my workspace",
			eventRepo:   "my repo",
			wantErr:     false,
			errContains: "",
		},
		{
			name:        "empty workspace via double slash",
			repoURL:     "https://bitbucket.org//my-repo",
			eventOrg:    "",
			eventRepo:   "my-repo",
			wantErr:     true,
			errContains: "failed to parse Repository CR URL",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setup != nil {
				tt.setup(t)
			}

			repo := &v1alpha1.Repository{
				Spec: v1alpha1.RepositorySpec{
					URL: tt.repoURL,
				},
			}

			event := &info.Event{
				Organization: tt.eventOrg,
				Repository:   tt.eventRepo,
			}

			err := validateRepositoryIdentity(repo, event)

			if tt.wantErr {
				assert.Assert(t, err != nil, "expected error but got nil")
				if tt.errContains != "" {
					assert.ErrorContains(t, err, tt.errContains)
				}
			} else {
				assert.NilError(t, err)
			}
		})
	}
}

// generateHMAC creates a valid HMAC signature for testing.
func generateHMAC(payload, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestValidateWebhookSignature(t *testing.T) {
	tests := []struct {
		name                 string
		webhookSecret        string
		signatureHeader      string
		payload              string
		sourceIPCheckEnabled bool
		wantErr              bool
		errContains          string
	}{
		{
			name:                 "valid HMAC with webhook secret configured",
			webhookSecret:        "my-secret-token",
			signatureHeader:      "", // Will be set in test
			payload:              `{"test": "payload"}`,
			sourceIPCheckEnabled: true, // Source IP is also enabled
			wantErr:              false,
		},
		{
			name:                 "valid HMAC with source-IP disabled",
			webhookSecret:        "my-secret-token",
			signatureHeader:      "", // Will be set in test
			payload:              `{"test": "payload"}`,
			sourceIPCheckEnabled: false,
			wantErr:              false,
		},
		{
			name:                 "webhook secret configured but no signature header",
			webhookSecret:        "my-secret-token",
			signatureHeader:      "",
			payload:              `{"test": "payload"}`,
			sourceIPCheckEnabled: true,
			wantErr:              true,
			errContains:          "no signature header present",
		},
		{
			name:                 "webhook secret configured but empty signature",
			webhookSecret:        "my-secret-token",
			signatureHeader:      "sha256=",
			payload:              `{"test": "payload"}`,
			sourceIPCheckEnabled: true,
			wantErr:              true,
			errContains:          "signature header is empty",
		},
		{
			name:                 "webhook secret configured but invalid HMAC",
			webhookSecret:        "my-secret-token",
			signatureHeader:      "sha256=invalid-signature-here",
			payload:              `{"test": "payload"}`,
			sourceIPCheckEnabled: true,
			wantErr:              true,
			errContains:          "HMAC signature validation failed",
		},
		{
			name:                 "webhook secret configured with wrong secret",
			webhookSecret:        "my-secret-token",
			signatureHeader:      "", // Will be set with wrong secret
			payload:              `{"test": "payload"}`,
			sourceIPCheckEnabled: true,
			wantErr:              true,
			errContains:          "HMAC signature validation failed",
		},
		{
			name:                 "no webhook secret and source-IP disabled - should fail",
			webhookSecret:        "",
			signatureHeader:      "",
			payload:              `{"test": "payload"}`,
			sourceIPCheckEnabled: false,
			wantErr:              true,
			errContains:          "no authentication mechanism enabled",
		},
		{
			name:                 "no webhook secret but source-IP enabled - allowed for backward compatibility",
			webhookSecret:        "",
			signatureHeader:      "",
			payload:              `{"test": "payload"}`,
			sourceIPCheckEnabled: true,
			wantErr:              false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup logger
			observer, _ := zapobserver.New(zap.InfoLevel)
			logger := zap.New(observer).Sugar()

			// Generate valid HMAC if signature header is empty and secret is configured
			signature := tt.signatureHeader
			if tt.webhookSecret != "" && tt.signatureHeader == "" && !tt.wantErr {
				signature = generateHMAC(tt.payload, tt.webhookSecret)
			}

			// Special case for "wrong secret" test
			if tt.name == "webhook secret configured with wrong secret" {
				signature = generateHMAC(tt.payload, "wrong-secret")
			}

			provider := &Provider{
				Logger: logger,
				pacInfo: &info.PacOpts{
					Settings: settings.Settings{
						BitbucketCloudCheckSourceIP: tt.sourceIPCheckEnabled,
					},
				},
			}

			event := &info.Event{
				Provider: &info.Provider{
					WebhookSecret: tt.webhookSecret,
				},
				Request: &info.Request{
					Header:  http.Header{},
					Payload: []byte(tt.payload),
				},
			}

			if signature != "" {
				event.Request.Header.Set(github.SHA256SignatureHeader, signature)
			}

			err := provider.Validate(context.Background(), &params.Run{}, event)

			if tt.wantErr {
				assert.Assert(t, err != nil, "expected error but got nil")
				if tt.errContains != "" {
					assert.ErrorContains(t, err, tt.errContains)
				}
			} else {
				assert.NilError(t, err)
			}
		})
	}
}

func TestValidateCombinedChecks(t *testing.T) {
	// Verify that HMAC and source-IP checks are both enforced when configured

	secret := "webhook-secret-token"
	payload := `{"repository": {"links": {"html": {"href": "https://bitbucket.org/test/repo"}}}}`
	validHMAC := generateHMAC(payload, secret)

	observer, _ := zapobserver.New(zap.InfoLevel)
	logger := zap.New(observer).Sugar()

	provider := &Provider{
		Logger: logger,
		pacInfo: &info.PacOpts{
			Settings: settings.Settings{
				BitbucketCloudCheckSourceIP: true,
			},
		},
	}

	// Test with valid HMAC and source-IP enabled
	event := &info.Event{
		Provider: &info.Provider{
			WebhookSecret: secret,
		},
		Request: &info.Request{
			Header: http.Header{
				github.SHA256SignatureHeader: []string{validHMAC},
			},
			Payload: []byte(payload),
		},
	}

	err := provider.Validate(context.Background(), &params.Run{}, event)
	assert.NilError(t, err, "valid HMAC with source-IP enabled should pass")

	// Test with invalid HMAC and source-IP enabled
	event.Request.Header.Set(github.SHA256SignatureHeader, "sha256=invalid")
	err = provider.Validate(context.Background(), &params.Run{}, event)
	assert.Assert(t, err != nil, "invalid HMAC should fail even with source-IP enabled")
	assert.ErrorContains(t, err, "HMAC signature validation failed")
}

func TestValidateSignatureRequired(t *testing.T) {
	// Ensure HMAC validation is enforced when webhook secret is configured

	secret := "test-secret"
	payload := `{"test": "data"}`

	observer, _ := zapobserver.New(zap.InfoLevel)
	logger := zap.New(observer).Sugar()

	provider := &Provider{
		Logger: logger,
		pacInfo: &info.PacOpts{
			Settings: settings.Settings{
				BitbucketCloudCheckSourceIP: true,
			},
		},
	}

	// Test scenario: webhook secret is configured but no signature provided
	event := &info.Event{
		Provider: &info.Provider{
			WebhookSecret: secret,
		},
		Request: &info.Request{
			Header:  http.Header{},
			Payload: []byte(payload),
		},
	}

	err := provider.Validate(context.Background(), &params.Run{}, event)

	// Should fail because secret is configured but signature is missing
	assert.Assert(t, err != nil, "HMAC validation should still run when source-IP check is enabled")
	assert.ErrorContains(t, err, "no signature header present")
}
