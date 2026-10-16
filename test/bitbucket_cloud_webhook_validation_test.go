//go:build e2e

package test

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"testing"

	"github.com/openshift-pipelines/pipelines-as-code/pkg/params"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params/info"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params/triggertype"
	tbb "github.com/openshift-pipelines/pipelines-as-code/test/pkg/bitbucketcloud"
	"github.com/openshift-pipelines/pipelines-as-code/test/pkg/options"
	"github.com/openshift-pipelines/pipelines-as-code/test/pkg/payload"
	"github.com/openshift-pipelines/pipelines-as-code/test/pkg/repository"
	twait "github.com/openshift-pipelines/pipelines-as-code/test/pkg/wait"
	"github.com/tektoncd/pipeline/pkg/names"
	"gotest.tools/v3/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// verifyWebhookRejection asserts that the controller logged the expected rejection
// reason for a webhook that should have been refused, and that no PipelineRun was
// created as a result.
func verifyWebhookRejection(ctx context.Context, t *testing.T, runcnx *params.Run, namespace, rejectionReason string) {
	t.Helper()

	globalNs, _, err := params.GetInstallLocation(ctx, runcnx)
	assert.NilError(t, err)
	ctx = info.StoreNS(ctx, globalNs)

	numLines := int64(300)
	sinceSeconds := int64(120)
	reg := regexp.MustCompile(regexp.QuoteMeta(rejectionReason))
	err = twait.RegexpMatchingInControllerLog(ctx, runcnx, *reg, 10, "controller", &numLines, &sinceSeconds)
	assert.NilError(t, err, "expected to find rejection reason %q in controller logs", rejectionReason)

	prs, err := runcnx.Clients.Tekton.TektonV1().PipelineRuns(namespace).List(ctx, metav1.ListOptions{})
	assert.NilError(t, err)
	assert.Equal(t, 0, len(prs.Items), "Expected no PipelineRuns but found %d", len(prs.Items))
}

// webhookConfig defines the configuration for a test webhook.
type webhookConfig struct {
	workspace       string
	repository      string
	repoURL         string
	signature       string
	useValidSecret  bool
	useWrongSecret  bool
	eventType       string
	expectRejection bool
	rejectionReason string
}

type webhookTestCase struct {
	name    string
	webhook webhookConfig
}

// TestBitbucketCloudHMACValidation tests HMAC signature validation for webhooks.
func TestBitbucketCloudHMACValidation(t *testing.T) {
	webhookSecret := os.Getenv("TEST_BITBUCKET_CLOUD_WEBHOOK_SECRET")
	if webhookSecret == "" {
		t.Fatal("TEST_BITBUCKET_CLOUD_WEBHOOK_SECRET environment variable is required")
	}

	elURL := os.Getenv("TEST_EL_URL")
	if elURL == "" {
		t.Fatal("TEST_EL_URL environment variable is required")
	}

	tests := []webhookTestCase{
		{
			name: "valid HMAC signature accepted",
			webhook: webhookConfig{
				eventType:       "pullrequest:created",
				useValidSecret:  true,
				expectRejection: false,
			},
		},
		{
			name: "missing HMAC signature when secret configured",
			webhook: webhookConfig{
				eventType:       "pullrequest:created",
				signature:       "",
				useValidSecret:  false,
				expectRejection: true,
				rejectionReason: "no signature header present",
			},
		},
		{
			name: "empty HMAC signature",
			webhook: webhookConfig{
				eventType:       "pullrequest:created",
				signature:       "sha256=",
				useValidSecret:  false,
				expectRejection: true,
				rejectionReason: "signature header is empty",
			},
		},
		{
			name: "invalid HMAC signature",
			webhook: webhookConfig{
				eventType:       "pullrequest:created",
				signature:       "sha256=hellopachellopachellopachellopachellopachellopachellopachellopac",
				useValidSecret:  false,
				expectRejection: true,
				rejectionReason: "HMAC signature validation failed",
			},
		},
		{
			name: "HMAC with wrong secret",
			webhook: webhookConfig{
				eventType:       "pullrequest:created",
				useWrongSecret:  true,
				expectRejection: true,
				rejectionReason: "HMAC signature validation failed",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var branchName string
			var prNumber int
			var commitSHA, signature string
			var payloadBytes []byte
			var authorAccountID, authorNickname string

			ctx := context.Background()
			targetNS := names.SimpleNameGenerator.RestrictLengthWithRandomSuffix("pac-e2e-sec")

			runcnx, opts, bprovider, err := tbb.Setup(ctx)
			assert.NilError(t, err)

			bcrepo := tbb.CreateCRD(ctx, t, bprovider, runcnx, opts, targetNS)
			defer repository.NSTearDown(ctx, t, runcnx, targetNS)

			// For valid webhook test, create a real PR with .tekton files
			if !tt.webhook.expectRejection {
				branchName = "pac-e2e-" + targetNS
				title := "Validation Test PR - " + targetNS

				entries, err := payload.GetEntries(
					map[string]string{".tekton/pipelinerun.yaml": "testdata/pipelinerun.yaml"},
					targetNS, options.MainBranch, triggertype.PullRequest.String(), map[string]string{},
				)
				assert.NilError(t, err)

				pr, repobranch := tbb.MakePR(t, bprovider, runcnx, bcrepo, opts, title, branchName, entries)
				prNumber = pr.ID

				hash, ok := repobranch.Target["hash"].(string)
				if !ok {
					t.Fatalf("Failed to extract commit hash from PR - test setup error, got: %+v", repobranch.Target)
				}
				commitSHA = hash
				t.Logf("Created PR #%d on branch %s with commit %s", prNumber, branchName, commitSHA[:8])

				profile, err := bprovider.Client().User.Profile()
				assert.NilError(t, err)
				authorAccountID = profile.AccountId
				authorNickname = profile.Nickname
			} else {
				commitSHA = "abc123def456"
			}

			repoURL := fmt.Sprintf("https://bitbucket.org/%s/%s", opts.Organization, opts.Repo)
			if tt.webhook.repoURL != "" {
				repoURL = tt.webhook.repoURL
			}

			workspace := tt.webhook.workspace
			if workspace == "" {
				workspace = opts.Organization
			}

			repo := tt.webhook.repository
			if repo == "" {
				repo = opts.Repo
			}

			if prNumber != 0 {
				payloadBytes = tbb.BuildWebhookPayloadWithPR(workspace, repo, repoURL, commitSHA, prNumber, authorAccountID, authorNickname)
			} else {
				payloadBytes = tbb.BuildWebhookPayload(workspace, repo, repoURL, commitSHA, authorAccountID, authorNickname)
			}

			switch {
			case tt.webhook.useValidSecret:
				signature = tbb.GenerateHMAC(payloadBytes, webhookSecret)
			case tt.webhook.useWrongSecret:
				signature = tbb.GenerateHMAC(payloadBytes, "wrong-secret-value")
			case tt.webhook.signature != "":
				signature = tt.webhook.signature
			}

			resp, err := tbb.SendWebhook(ctx, t, elURL, payloadBytes, signature, tt.webhook.eventType)
			assert.NilError(t, err)
			defer resp.Body.Close()

			t.Logf("Event listener response status: %d", resp.StatusCode)

			if tt.webhook.expectRejection {
				verifyWebhookRejection(ctx, t, runcnx, targetNS, tt.webhook.rejectionReason)
				t.Logf("Webhook rejected as expected")
			} else {
				_, err := twait.UntilPipelineRunsFinished(ctx, runcnx.Clients, twait.Opts{
					Namespace:       targetNS,
					MinNumberStatus: 1,
					PollTimeout:     twait.DefaultTimeout,
					TargetSHA:       []string{commitSHA},
				})
				assert.NilError(t, err)
				t.Logf("Webhook accepted - PipelineRun created")
			}
		})
	}
}

// TestBitbucketCloudRepositoryIdentityValidation tests repository identity validation.
func TestBitbucketCloudRepositoryIdentityValidation(t *testing.T) {
	webhookSecret := os.Getenv("TEST_BITBUCKET_CLOUD_WEBHOOK_SECRET")
	if webhookSecret == "" {
		t.Fatal("TEST_BITBUCKET_CLOUD_WEBHOOK_SECRET environment variable is required")
	}

	elURL := os.Getenv("TEST_EL_URL")
	if elURL == "" {
		t.Fatal("TEST_EL_URL environment variable is required")
	}

	tests := []webhookTestCase{
		{
			name: "matching workspace and repository",
			webhook: webhookConfig{
				workspace:       "",
				repository:      "",
				eventType:       "pullrequest:created",
				useValidSecret:  true,
				expectRejection: false,
			},
		},
		{
			name: "workspace mismatch",
			webhook: webhookConfig{
				workspace:       "different-workspace",
				repository:      "",
				eventType:       "pullrequest:created",
				useValidSecret:  true,
				expectRejection: true,
				rejectionReason: "workspace mismatch",
			},
		},
		{
			name: "repository mismatch",
			webhook: webhookConfig{
				workspace:       "",
				repository:      "different-repo",
				eventType:       "pullrequest:created",
				useValidSecret:  true,
				expectRejection: true,
				rejectionReason: "repository mismatch",
			},
		},
		{
			name: "both workspace and repository mismatch",
			webhook: webhookConfig{
				workspace:       "different-workspace",
				repository:      "different-repo",
				eventType:       "pullrequest:created",
				useValidSecret:  true,
				expectRejection: true,
				rejectionReason: "workspace mismatch",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var branchName string
			var prNumber int
			var commitSHA string
			var payloadBytes []byte
			var authorAccountID, authorNickname string

			ctx := context.Background()
			targetNS := names.SimpleNameGenerator.RestrictLengthWithRandomSuffix("pac-e2e-sec")

			runcnx, opts, bprovider, err := tbb.Setup(ctx)
			assert.NilError(t, err)

			bcrepo := tbb.CreateCRD(ctx, t, bprovider, runcnx, opts, targetNS)
			defer repository.NSTearDown(ctx, t, runcnx, targetNS)

			if !tt.webhook.expectRejection {
				branchName = "pac-e2e-" + targetNS
				title := "Validation Test PR - " + targetNS

				entries, err := payload.GetEntries(
					map[string]string{".tekton/pipelinerun.yaml": "testdata/pipelinerun.yaml"},
					targetNS, options.MainBranch, triggertype.PullRequest.String(), map[string]string{},
				)
				assert.NilError(t, err)

				pr, repobranch := tbb.MakePR(t, bprovider, runcnx, bcrepo, opts, title, branchName, entries)
				prNumber = pr.ID

				hash, ok := repobranch.Target["hash"].(string)
				if !ok {
					t.Fatalf("Failed to extract commit hash from PR - test setup error, got: %+v", repobranch.Target)
				}
				commitSHA = hash
				t.Logf("Created PR #%d on branch %s with commit %s", prNumber, branchName, commitSHA[:8])

				profile, err := bprovider.Client().User.Profile()
				assert.NilError(t, err)
				authorAccountID = profile.AccountId
				authorNickname = profile.Nickname
			} else {
				commitSHA = "abc123def456"
			}

			workspace := tt.webhook.workspace
			if workspace == "" {
				workspace = opts.Organization
			}

			repo := tt.webhook.repository
			if repo == "" {
				repo = opts.Repo
			}

			repoURL := tt.webhook.repoURL
			if repoURL == "" {
				repoURL = fmt.Sprintf("https://bitbucket.org/%s/%s", opts.Organization, opts.Repo)
			}

			if prNumber != 0 {
				payloadBytes = tbb.BuildWebhookPayloadWithPR(workspace, repo, repoURL, commitSHA, prNumber, authorAccountID, authorNickname)
			} else {
				payloadBytes = tbb.BuildWebhookPayload(workspace, repo, repoURL, commitSHA, authorAccountID, authorNickname)
			}

			signature := tbb.GenerateHMAC(payloadBytes, webhookSecret)

			resp, err := tbb.SendWebhook(ctx, t, elURL, payloadBytes, signature, tt.webhook.eventType)
			assert.NilError(t, err)
			defer resp.Body.Close()

			t.Logf("Event listener response status: %d", resp.StatusCode)

			if tt.webhook.expectRejection {
				verifyWebhookRejection(ctx, t, runcnx, targetNS, tt.webhook.rejectionReason)
				t.Logf("Webhook rejected as expected")
			} else {
				_, err := twait.UntilPipelineRunsFinished(ctx, runcnx.Clients, twait.Opts{
					Namespace:       targetNS,
					MinNumberStatus: 1,
					PollTimeout:     twait.DefaultTimeout,
					TargetSHA:       []string{commitSHA},
				})
				assert.NilError(t, err)
				t.Logf("Webhook accepted - PipelineRun created")
			}
		})
	}
}

// TestBitbucketCloudCombinedValidation tests combined validation scenarios.
func TestBitbucketCloudCombinedValidation(t *testing.T) {
	webhookSecret := os.Getenv("TEST_BITBUCKET_CLOUD_WEBHOOK_SECRET")
	if webhookSecret == "" {
		t.Fatal("TEST_BITBUCKET_CLOUD_WEBHOOK_SECRET environment variable is required")
	}

	elURL := os.Getenv("TEST_EL_URL")
	if elURL == "" {
		t.Fatal("TEST_EL_URL environment variable is required")
	}

	tests := []webhookTestCase{
		{
			name: "mismatched identity and missing HMAC",
			webhook: webhookConfig{
				workspace:       "different-workspace",
				repository:      "different-repo",
				eventType:       "pullrequest:created",
				signature:       "",
				useValidSecret:  false,
				expectRejection: true,
				rejectionReason: "no signature header present",
			},
		},
		{
			name: "mismatched identity with valid HMAC",
			webhook: webhookConfig{
				workspace:       "different-workspace",
				repository:      "different-repo",
				eventType:       "pullrequest:created",
				useValidSecret:  true,
				expectRejection: true,
				rejectionReason: "workspace mismatch",
			},
		},
		{
			name: "valid identity with invalid HMAC",
			webhook: webhookConfig{
				workspace:       "",
				repository:      "",
				eventType:       "pullrequest:created",
				useWrongSecret:  true,
				expectRejection: true,
				rejectionReason: "HMAC signature validation failed",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var branchName, commitSHA, signature string
			var prNumber int
			var payloadBytes []byte

			ctx := context.Background()
			targetNS := names.SimpleNameGenerator.RestrictLengthWithRandomSuffix("pac-e2e-sec")

			runcnx, opts, bprovider, err := tbb.Setup(ctx)
			assert.NilError(t, err)

			bcrepo := tbb.CreateCRD(ctx, t, bprovider, runcnx, opts, targetNS)
			defer repository.NSTearDown(ctx, t, runcnx, targetNS)

			if !tt.webhook.expectRejection {
				branchName = "pac-e2e-" + targetNS
				title := "Validation Test PR - " + targetNS

				entries, err := payload.GetEntries(
					map[string]string{".tekton/pipelinerun.yaml": "testdata/pipelinerun.yaml"},
					targetNS, options.MainBranch, triggertype.PullRequest.String(), map[string]string{},
				)
				assert.NilError(t, err)

				pr, repobranch := tbb.MakePR(t, bprovider, runcnx, bcrepo, opts, title, branchName, entries)
				prNumber = pr.ID

				// Extract commit SHA from branch
				hash, ok := repobranch.Target["hash"].(string)
				if !ok {
					t.Fatalf("Failed to extract commit hash from PR - test setup error, got: %+v", repobranch.Target)
				}
				commitSHA = hash
				t.Logf("Created PR #%d on branch %s with commit %s", prNumber, branchName, commitSHA[:8])
			} else {
				commitSHA = "abc123def456"
			}

			workspace := tt.webhook.workspace
			if workspace == "" {
				workspace = opts.Organization
			}

			repo := tt.webhook.repository
			if repo == "" {
				repo = opts.Repo
			}

			repoURL := fmt.Sprintf("https://bitbucket.org/%s/%s", opts.Organization, opts.Repo)
			// All combined cases expect rejection and never reach the access
			// check, so the placeholder author (empty values) is sufficient.
			if prNumber != 0 {
				payloadBytes = tbb.BuildWebhookPayloadWithPR(workspace, repo, repoURL, commitSHA, prNumber, "", "")
			} else {
				payloadBytes = tbb.BuildWebhookPayload(workspace, repo, repoURL, commitSHA, "", "")
			}

			switch {
			case tt.webhook.useValidSecret:
				signature = tbb.GenerateHMAC(payloadBytes, webhookSecret)
			case tt.webhook.useWrongSecret:
				signature = tbb.GenerateHMAC(payloadBytes, "wrong-secret-value")
			case tt.webhook.signature != "":
				signature = tt.webhook.signature
			}

			resp, err := tbb.SendWebhook(ctx, t, elURL, payloadBytes, signature, tt.webhook.eventType)
			assert.NilError(t, err)
			defer resp.Body.Close()

			t.Logf("Event listener response status: %d", resp.StatusCode)

			verifyWebhookRejection(ctx, t, runcnx, targetNS, tt.webhook.rejectionReason)
			t.Logf("Webhook rejected as expected: %s", tt.webhook.rejectionReason)
		})
	}
}
