package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	ghinstallation "github.com/bradleyfalzon/ghinstallation/v2"

	// ghinstallation.Transport.InstallationTokenOptions is typed against this
	// specific go-github major version; keep in sync with its go.mod.
	githubv88 "github.com/google/go-github/v88/github"
	"github.com/google/go-github/v93/github"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/keys"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/v1alpha1"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/gitclient"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/kubeinteraction"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/opscomments"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params/info"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params/triggertype"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/provider"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/provider/retryhttp"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/secrets"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/sort"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	maxRetriesForMergeCommit = 3
	githubNoreplyEmail       = "noreply@github.com"
	githubWebFlowUser        = "web-flow"

	githubAppTokenMintBlockedLog      = "[SECURITY] Blocked GitHub App token minting before webhook signature validation completed"
	githubEndpointValidationFailedLog = "GitHub App token minting blocked: endpoint validation failed"
)

// GetAppIDAndPrivateKey retrieves the GitHub application ID and private key from a secret in the specified namespace.
// It takes a context, namespace, and Kubernetes client as input parameters.
// It returns the application ID (int64), private key ([]byte), and an error if any.
func (v *Provider) GetAppIDAndPrivateKey(ctx context.Context, ns string, kube kubernetes.Interface) (int64, []byte, error) {
	paramsinfo := &v.Run.Info
	secret, err := kube.CoreV1().Secrets(ns).Get(ctx, paramsinfo.Controller.Secret, metav1.GetOptions{})
	if err != nil {
		return 0, []byte{}, fmt.Errorf("could not get the secret %s in ns %s: %w", paramsinfo.Controller.Secret, ns, err)
	}

	appID := secret.Data[keys.GithubApplicationID]
	applicationID, err := strconv.ParseInt(strings.TrimSpace(string(appID)), 10, 64)
	if err != nil {
		return 0, []byte{}, fmt.Errorf("could not parse the github application_id number from secret: %w", err)
	}

	privateKey := secret.Data[keys.GithubPrivateKey]
	return applicationID, privateKey, nil
}

func (v *Provider) GetAppToken(ctx context.Context, kube kubernetes.Interface, gheURL string, installationID int64, ns string) (string, error) {
	endpoint, err := trustedAPIEndpointForHost(ctx, v.Run, gheURL)
	if err != nil {
		return "", err
	}
	gheURL, err = endpoint.BaseURLForClient()
	if err != nil {
		return "", err
	}
	reqTokenURL, err := AppTokenTestAPIURL()
	if err != nil {
		return "", err
	}
	applicationID, privateKey, err := v.GetAppIDAndPrivateKey(ctx, ns, kube)
	if err != nil {
		return "", err
	}
	v.ApplicationID = &applicationID
	tr := http.DefaultTransport

	itr, err := ghinstallation.New(tr, applicationID, installationID, privateKey)
	if err != nil {
		return "", err
	}
	opts := &githubv88.InstallationTokenOptions{}
	switch {
	case len(v.RepositoryIDs) > 0:
		opts.RepositoryIDs = v.RepositoryIDs
	case len(v.RepositoryNames) > 0:
		opts.Repositories = v.RepositoryNames
	}
	itr.InstallationTokenOptions = opts

	// This is a hack when we have auth and api disassociated like in our
	// unittests since we are using a custom http server with httptest
	if reqTokenURL != "" {
		itr.BaseURL = reqTokenURL
		v.APIURL = &reqTokenURL
	}

	// wrap the installation transport with the retry transport when enabled
	var apiTransport http.RoundTripper = itr
	if retryOpts := v.retryOptions(); retryOpts != nil {
		apiTransport = retryhttp.Wrap(itr, *retryOpts)
	}

	if gheURL != "" {
		if !strings.HasPrefix(gheURL, "https://") && !strings.HasPrefix(gheURL, "http://") {
			gheURL = "https://" + gheURL
		}
		uploadURL := gheURL + "/api/uploads"
		v.ghClient, err = github.NewClient(github.WithTransport(apiTransport), github.WithEnterpriseURLs(gheURL, uploadURL))
		if err != nil {
			return "", fmt.Errorf("failed to create github enterprise client for %s: %w", gheURL, err)
		}
		itr.BaseURL = strings.TrimSuffix(v.Client().BaseURL(), "/")
	} else {
		v.ghClient, err = github.NewClient(github.WithTransport(apiTransport))
		if err != nil {
			return "", err
		}
	}

	// Get a token ASAP because we need it for setting private repos
	token, err := itr.Token(ctx)
	if err != nil {
		return "", err
	}
	v.tokenExpiresAt, _, err = itr.Expiry()
	if err != nil {
		return "", err
	}
	v.Token = new(token)

	return token, err
}

func (v *Provider) initGitHubWebhookClient(ctx context.Context, event *info.Event, repo *v1alpha1.Repository) error {
	kint, err := kubeinteraction.NewKubernetesInteraction(v.Run)
	if err != nil {
		return err
	}

	return gitclient.SetupAuthenticatedClient(ctx, v, kint, v.Run, event, repo, nil, v.pacInfo, v.Logger)
}

func validateAppWebhookSignature(ctx context.Context, run *params.Run, event *info.Event) error {
	signature := event.Request.Header.Get(github.SHA256SignatureHeader)
	if signature == "" {
		signature = event.Request.Header.Get(github.SHA1SignatureHeader)
	}
	if signature == "" || signature == "sha1=" {
		return fmt.Errorf("no signature has been detected, for security reason we are not allowing webhooks that has no secret")
	}

	kint, err := kubeinteraction.NewKubernetesInteraction(run)
	if err != nil {
		return err
	}
	event.Provider.WebhookSecret, err = secrets.GetCurrentNSWebhookSecret(ctx, kint, run)
	if err != nil {
		return err
	}
	if event.Provider.WebhookSecret == "" {
		return fmt.Errorf("no webhook secret has been set in controller secret")
	}
	return github.ValidateSignature(signature, event.Request.Payload, []byte(event.Provider.WebhookSecret))
}

func (v *Provider) parseEventType(request *http.Request, event *info.Event) error {
	event.EventType = request.Header.Get("X-GitHub-Event")
	if event.EventType == "" {
		return fmt.Errorf("failed to find event type in request header")
	}

	if event.EventType == "push" {
		event.TriggerTarget = triggertype.Push
	} else {
		event.TriggerTarget = triggertype.PullRequest
	}

	return nil
}

type Payload struct {
	Installation struct {
		ID *int64 `json:"id"`
	} `json:"installation"`
	Repository struct {
		ID      *int64 `json:"id"`
		HTMLURL string `json:"html_url"`
	} `json:"repository"`
}

func getInstallationAndRepoIDFromPayload(payload string) (int64, int64, error) {
	var data Payload
	if err := json.Unmarshal([]byte(payload), &data); err != nil {
		return -1, -1, err
	}

	installationID, repoID := int64(-1), int64(-1)
	if data.Installation.ID != nil {
		installationID = *data.Installation.ID
	}
	if data.Repository.ID != nil {
		repoID = *data.Repository.ID
	}

	return installationID, repoID, nil
}

// errNoRepositoryInPayload marks a payload that names no repository at all.
// GitHub App level deliveries (ping, installation, installation_repositories,
// marketplace_purchase) are legitimately shaped that way, so this is a normal
// condition and not an attempt at redirecting the controller.
var errNoRepositoryInPayload = errors.New("payload carries no repository, so it names no host")

func githubEndpointFromPayload(enterpriseHeader, payload string) (APIEndpoint, error) {
	var data Payload
	if err := json.Unmarshal([]byte(payload), &data); err != nil {
		return APIEndpoint{}, err
	}
	if data.Repository.HTMLURL == "" {
		return APIEndpoint{}, errNoRepositoryInPayload
	}
	repoURL, err := url.Parse(data.Repository.HTMLURL)
	if err != nil || repoURL.Scheme != "https" || repoURL.Host == "" || repoURL.User != nil {
		return APIEndpoint{}, fmt.Errorf("invalid repository URL in GitHub payload")
	}
	endpoint, err := resolveUntrustedAPIEndpoint(repoURL.Host)
	if err != nil {
		return APIEndpoint{}, err
	}
	if enterpriseHeader != "" {
		headerEndpoint, err := resolveUntrustedAPIEndpoint(enterpriseHeader)
		if err != nil {
			return APIEndpoint{}, fmt.Errorf("invalid X-GitHub-Enterprise-Host header: %w", err)
		}
		if endpoint.RepositoryHost != headerEndpoint.RepositoryHost {
			return APIEndpoint{}, fmt.Errorf("GitHub enterprise header host %q does not match signed repository host %q", headerEndpoint.RepositoryHost, endpoint.RepositoryHost)
		}
	}
	return endpoint, nil
}

func authenticatedGitHubEndpoint(ctx context.Context, run *params.Run, enterpriseHeader, payload string) (APIEndpoint, error) {
	endpoint, err := githubEndpointFromPayload(enterpriseHeader, payload)
	if err != nil {
		return APIEndpoint{}, err
	}
	return authenticatedAPIEndpoint(ctx, run, endpoint.RepositoryHost)
}

// trustedGitHubEndpointFromPayload resolves the endpoint of a webhook whose
// signature was verified against a per Repository secret. That secret belongs to
// the tenant, not to the controller, so the host is only checked against the
// allowlist and never recorded: otherwise any namespace owner could rewrite the
// controller wide policy.
func trustedGitHubEndpointFromPayload(ctx context.Context, run *params.Run, enterpriseHeader, payload string) (APIEndpoint, error) {
	endpoint, err := githubEndpointFromPayload(enterpriseHeader, payload)
	if err != nil {
		return APIEndpoint{}, err
	}
	return trustedAPIEndpointForHost(ctx, run, endpoint.RepositoryHost)
}

func (v *Provider) logBlockedGitHubAppTokenMint(request *http.Request, event *info.Event, installationID int64, reason string, err error) {
	v.Logger.Errorw(
		githubEndpointValidationFailedLog,
		"severity", "warning",
		"security-impact", "github-untrusted-endpoint-blocked",
		"reason", reason,
		"error", err,
		"event-type", event.EventType,
		"installation-id", installationID,
		"github-enterprise-host-present", request.Header.Get("X-GitHub-Enterprise-Host") != "",
		"remote-addr", request.RemoteAddr,
	)
}

func (v *Provider) logGitHubAppTokenMintValidationFailure(request *http.Request, event *info.Event, installationID int64, reason string, err error) {
	v.Logger.Warnw(
		githubAppTokenMintBlockedLog,
		"severity", "warning",
		"security-impact", "github-app-token-mint-blocked",
		"reason", reason,
		"error", err,
		"event-type", event.EventType,
		"installation-id", installationID,
		"github-enterprise-host-present", request.Header.Get("X-GitHub-Enterprise-Host") != "",
		"remote-addr", request.RemoteAddr,
	)
}

// ParsePayload will parse the payload and return the event
// it generate the github app token targeting the installation id
// this pieces of code is a bit messy because we need first getting a token to
// before parsing the payload.
//
// We need to get the token at first because in some case when coming from pull request
// comment (or recheck from the UI) we will use that token to get
// information about the PR that is not part of the payload.
//
// We then regenerate a second time the token scoped to the repo where the
// payload come from so we can avoid the scenario where an admin install the
// app on a github org which has a mixed of private and public repos and some of
// the public users should not have access to the private repos.
//
// Validate the webhook signature before generating an app token because the token
// request signs a GitHub App JWT locally and sends it to the selected API host.
func (v *Provider) ParsePayload(ctx context.Context, run *params.Run, request *http.Request, payload string) (*info.Event, error) {
	// ParsePayload is really happening before SetClient so let's set this at first here.
	// Only apply for GitHub provider since we do fancy token creation at payload parsing
	v.Run = run
	event := info.NewEvent()
	event.Request = &info.Request{
		Header:  request.Header,
		Payload: bytes.TrimSpace([]byte(payload)),
	}
	systemNS := info.GetNS(ctx)
	if err := v.parseEventType(request, event); err != nil {
		return nil, err
	}
	installationIDFrompayload, repoIDFromPayload, err := getInstallationAndRepoIDFromPayload(payload)
	if err != nil {
		return nil, err
	}
	if isRepositorylessAppEvent(event.EventType) {
		if _, endpointErr := githubEndpointFromPayload("", payload); errors.Is(endpointErr, errNoRepositoryInPayload) {
			// These deliveries carry no repository and therefore need neither a
			// provider endpoint nor an installation token. When an installation ID
			// identifies this as an App delivery, authenticate it before skipping.
			if installationIDFrompayload != -1 {
				if err := validateAppWebhookSignature(ctx, run, event); err != nil {
					v.logGitHubAppTokenMintValidationFailure(request, event, installationIDFrompayload, "webhook-signature-validation-failed", err)
					return nil, err
				}
			}
			v.Logger.Debugf("skipping GitHub App %s delivery without a repository", event.EventType)
			return nil, nil
		}
	}
	if installationIDFrompayload != -1 {
		var err error
		if err := validateAppWebhookSignature(ctx, run, event); err != nil {
			v.logGitHubAppTokenMintValidationFailure(request, event, installationIDFrompayload, "webhook-signature-validation-failed", err)
			return nil, err
		}
		endpoint, err := authenticatedGitHubEndpoint(ctx, run, request.Header.Get("X-GitHub-Enterprise-Host"), payload)
		if err != nil {
			v.logBlockedGitHubAppTokenMint(request, event, installationIDFrompayload, "enterprise-host-validation-failed", err)
			return nil, err
		}
		// TODO: move this out of here when we move al config inside context
		if event.Provider.Token, err = v.GetAppToken(ctx, run.Clients.Kube, endpoint.BaseURL, installationIDFrompayload, systemNS); err != nil {
			return nil, err
		}
		event.Provider.URL = endpoint.BaseURL
		event.GHEURL = endpoint.BaseURL
	}

	if repoIDFromPayload > 0 {
		v.RepositoryIDs = []int64{repoIDFromPayload}
	}

	eventInt, err := github.ParseWebHook(event.EventType, []byte(payload))
	if err != nil {
		return nil, err
	}

	// should not get invalid json since we already check it in github.ParseWebHook
	_ = json.Unmarshal([]byte(payload), &eventInt)

	processedEvent, err := v.processEvent(ctx, event, eventInt)
	if err != nil {
		return nil, err
	}

	if processedEvent == nil {
		return nil, nil
	}

	processedEvent.Event = eventInt
	processedEvent.InstallationID = installationIDFrompayload
	processedEvent.GHEURL = event.GHEURL
	processedEvent.Provider.URL = event.Provider.URL

	return processedEvent, nil
}

func isRepositorylessAppEvent(eventType string) bool {
	switch eventType {
	case "ping", "installation", "installation_repositories", "marketplace_purchase":
		return true
	default:
		return false
	}
}

// getPullRequestsWithCommit lists the all pull requests associated with given commit.
// It implements retry logic with exponential backoff to handle cases where GitHub's API
// hasn't yet indexed the PR-to-commit association (e.g., immediately after a merge commit).
func (v *Provider) getPullRequestsWithCommit(ctx context.Context, sha, org, repo string, isMergeCommit bool) ([]*github.PullRequest, error) {
	if v.ghClient == nil {
		return nil, fmt.Errorf("github client is not initialized")
	}

	// Validate input parameters
	if sha == "" {
		return nil, fmt.Errorf("sha cannot be empty")
	}
	if org == "" {
		return nil, fmt.Errorf("organization cannot be empty")
	}
	if repo == "" {
		return nil, fmt.Errorf("repository cannot be empty")
	}

	// For merge commits, retry the API call to handle potential delays in GitHub's API indexing the PR-to-commit association.
	maxRetries := 0

	if isMergeCommit {
		maxRetries = maxRetriesForMergeCommit
	}

	const initialBackoff = 1 * time.Second

	for attempt := 0; attempt <= maxRetries; attempt++ {
		opts := &github.ListOptions{
			PerPage: 100, // GitHub's maximum per page
		}

		pullRequests := []*github.PullRequest{}

		for {
			// Use the "List pull requests associated with a commit" API to check if the commit is part of any open PR
			prs, resp, err := wrapAPI(v, "list_pull_requests_with_commit", func() ([]*github.PullRequest, *github.Response, error) {
				return v.Client().PullRequests.ListPullRequestsWithCommit(ctx, org, repo, sha, opts)
			})
			if err != nil {
				// Log the error for debugging purposes
				v.Logger.Debugf("Failed to list pull requests for commit %s in %s/%s: %v", sha, org, repo, err)
				return nil, fmt.Errorf("failed to list pull requests for commit %s: %w", sha, err)
			}

			pullRequests = append(pullRequests, prs...)

			// Check if there are more pages
			if resp == nil || resp.NextPage == 0 {
				break
			}
			opts.Page = resp.NextPage
		}

		// If we found pull requests, return them immediately
		if len(pullRequests) > 0 {
			return pullRequests, nil
		}

		// If this is not the last attempt and we got an empty result, retry with exponential backoff
		// This handles the case where GitHub's API hasn't indexed the PR-to-commit association yet
		// (common when a PR is merged via Merge Commit strategy)
		if attempt < maxRetries {
			backoff := time.Duration(1<<uint(attempt)) * initialBackoff // #nosec G115
			v.Logger.Debugf("No pull requests found for commit %s in %s/%s (attempt %d/%d), retrying after %v", sha, org, repo, attempt+1, maxRetries+1, backoff)

			// Wait with exponential backoff, but respect context cancellation
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-v.getClock().After(backoff):
			}
		}
	}

	// After all retries, return empty list (no error, as this is a valid state)
	return []*github.PullRequest{}, nil
}

// isCommitPartOfPullRequest checks if the commit from a push event is part of an open pull request
// If it is, it returns true and the PR number.
func (v *Provider) isCommitPartOfPullRequest(sha, org, repo string, prs []*github.PullRequest) (bool, int) {
	// Check if any of the returned PRs are open
	for _, pr := range prs {
		if pr.GetState() == "open" {
			v.Logger.Debugf("Commit %s is part of open PR #%d in %s/%s", sha, pr.GetNumber(), org, repo)
			return true, pr.GetNumber()
		}
	}

	v.Logger.Debugf("Commit %s is not part of any open pull request in %s/%s", sha, org, repo)
	return false, 0
}

func selectSingleOpenPullRequest(prs []*github.PullRequest) (*github.PullRequest, error) {
	var found *github.PullRequest
	count := 0
	for _, pr := range prs {
		if pr.GetState() == "open" {
			count++
			if count == 1 {
				found = pr
			}
		}
	}
	switch count {
	case 0:
		return nil, nil
	case 1:
		return found, nil
	default:
		return nil, fmt.Errorf("found %d open pull requests associated with the commit", count)
	}
}

func selectSinglePullRequestFromPayload(prs []*github.PullRequest, eventName string) (*github.PullRequest, error) {
	// A commit can be present in multiple open PRs. Re-runs must not guess which
	// PR to target from webhook ordering because that can route work to the wrong PR.
	switch len(prs) {
	case 0:
		return nil, nil
	case 1:
		return prs[0], nil
	default:
		return nil, fmt.Errorf("cannot determine pull request for %s rerequest: found %d associated pull requests in webhook payload", eventName, len(prs))
	}
}

func filterPullRequestsByHeadSHA(prs []*github.PullRequest, sha string) []*github.PullRequest {
	matches := []*github.PullRequest{}
	for _, pr := range prs {
		if pr.GetHead().GetSHA() == sha {
			matches = append(matches, pr)
		}
	}
	return matches
}

func (v *Provider) findOpenPullRequestBySHA(ctx context.Context, org, repo, sha string) (*github.PullRequest, error) {
	opts := &github.PullRequestListOptions{
		State:       "open",
		Sort:        "updated",
		ListOptions: github.ListOptions{PerPage: 100},
	}

	var matches []*github.PullRequest
	for {
		prs, resp, err := wrapAPI(v, "list_pull_requests", func() ([]*github.PullRequest, *github.Response, error) {
			return v.Client().PullRequests.List(ctx, org, repo, opts)
		})
		if err != nil {
			return nil, fmt.Errorf("failed to list open pull requests in %s/%s: %w", org, repo, err)
		}

		matches = append(matches, filterPullRequestsByHeadSHA(prs, sha)...)

		if resp == nil || resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}

	return selectSingleOpenPullRequest(matches)
}

func (v *Provider) resolveReRequestPullRequest(ctx context.Context, runevent *info.Event) (*github.PullRequest, error) {
	prs, err := v.getPullRequestsWithCommit(ctx, runevent.SHA, runevent.Organization, runevent.Repository, false)
	if err != nil {
		return nil, err
	}

	pr, err := selectSingleOpenPullRequest(filterPullRequestsByHeadSHA(prs, runevent.SHA))
	if err != nil {
		return nil, err
	}
	if pr != nil {
		return pr, nil
	}

	// ListPullRequestsWithCommit may return no matches for fork PR commits.
	v.Logger.Infof("No PR found via commits API for SHA %s, falling back to open PR listing", runevent.SHA)
	return v.findOpenPullRequestBySHA(ctx, runevent.Organization, runevent.Repository, runevent.SHA)
}

func (v *Provider) setReRequestSender(runevent *info.Event, sender *github.User) {
	// Authorize reruns as the actor who clicked Re-run; otherwise PR population falls back to the PR author.
	runevent.Sender = sender.GetLogin()
	v.userType = sender.GetType()
}

func (v *Provider) processEvent(ctx context.Context, event *info.Event, eventInt any) (*info.Event, error) {
	var processedEvent *info.Event
	var err error

	processedEvent = info.NewEvent()
	// need this for validating the webhook signature
	processedEvent.Request = event.Request

	switch gitEvent := eventInt.(type) {
	case *github.CheckRunEvent:
		if v.ghClient == nil {
			return nil, fmt.Errorf("check run rerequest is only supported with github apps integration")
		}

		if *gitEvent.Action != "rerequested" {
			return nil, fmt.Errorf("only issue recheck is supported in checkrunevent")
		}
		return v.handleReRequestEvent(ctx, gitEvent)
	case *github.CheckSuiteEvent:
		if v.ghClient == nil {
			return nil, fmt.Errorf("check suite rerequest is only supported with github apps integration")
		}

		if *gitEvent.Action != "rerequested" {
			return nil, fmt.Errorf("only issue recheck is supported in checkrunevent")
		}
		return v.handleCheckSuites(ctx, gitEvent)
	case *github.IssueCommentEvent:
		processedEvent, err = v.handleIssueCommentEvent(ctx, gitEvent, processedEvent)
		if err != nil {
			return nil, err
		}
	case *github.CommitCommentEvent:
		if v.ghClient == nil {
			return nil, fmt.Errorf("no github client has been initialized, " +
				"exiting... (hint: did you forget setting a secret on your repo?)")
		}
		processedEvent, err = v.handleCommitCommentEvent(ctx, gitEvent)
		if err != nil {
			return nil, err
		}
	case *github.PushEvent:
		if gitEvent.GetRepo() == nil {
			return nil, errors.New("error parsing payload the repository should not be nil")
		}

		// When a branch is deleted via repository UI, it triggers a push event.
		// However, Pipelines as Code does not support handling branch delete events,
		// so we return an error here to indicate this unsupported operation.
		if gitEvent.After != nil {
			if provider.IsZeroSHA(*gitEvent.After) {
				return nil, fmt.Errorf("branch %s has been deleted, exiting", gitEvent.GetRef())
			}
		}

		// Check if this push commit is part of an open pull request
		sha := gitEvent.GetHeadCommit().GetID()
		if sha == "" {
			sha = gitEvent.GetBefore()
		}
		org := gitEvent.GetRepo().GetOwner().GetLogin()
		repoName := gitEvent.GetRepo().GetName()

		// when the commit is a merge commit, either email is 'noreply@github.com' or name is 'web-flow'
		isMergeCommit := gitEvent.GetHeadCommit().GetCommitter().GetEmail() == githubNoreplyEmail ||
			gitEvent.GetHeadCommit().GetCommitter().GetName() == githubWebFlowUser

		// First get all the pull requests associated with this commit so that we can reuse the output to check
		// whether the commit is included in any PR or not, and if this push is generated on PR merge event, we can
		// assign PR number to `pull_request_number` variable.
		prs, err := v.getPullRequestsWithCommit(ctx, sha, org, repoName, isMergeCommit)
		if err != nil {
			v.Logger.Warnf("Error getting pull requests associated with the commit in this push event: %v", err)
		}

		isGitTagEvent := strings.HasPrefix(gitEvent.GetRef(), "refs/tags/")

		if v.pacInfo.SkipPushEventForPRCommits && isGitTagEvent {
			v.Logger.Infof("Processing tag push event for commit %s despite skip-push-events-for-pr-commits being enabled (tag events are excluded from this setting)", sha)
		}

		// Only check if the flag is enabled, and there are pull requests associated with this commit, and it's not a tag push event.
		if v.pacInfo.SkipPushEventForPRCommits && len(prs) > 0 && !isGitTagEvent {
			isPartOfPR, prNumber := v.isCommitPartOfPullRequest(sha, org, repoName, prs)

			// If the commit is part of a PR, skip processing the push event
			if isPartOfPR {
				v.Logger.Infof("Skipping push event for commit %s as it belongs to pull request #%d", sha, prNumber)
				return nil, nil
			}
		}

		// if there are pull requests associated with this commit, first pull request number will be used
		// for `pull_request_number` dynamic variable.
		if len(prs) > 0 {
			processedEvent.PullRequestNumber = *prs[0].Number
		}

		processedEvent.Organization = gitEvent.GetRepo().GetOwner().GetLogin()
		processedEvent.Repository = gitEvent.GetRepo().GetName()
		processedEvent.DefaultBranch = gitEvent.GetRepo().GetDefaultBranch()
		processedEvent.URL = gitEvent.GetRepo().GetHTMLURL()
		v.RepositoryIDs = []int64{gitEvent.GetRepo().GetID()}
		processedEvent.SHA = sha
		processedEvent.SHAURL = gitEvent.GetHeadCommit().GetURL()
		processedEvent.SHATitle = gitEvent.GetHeadCommit().GetMessage()
		processedEvent.Sender = gitEvent.GetSender().GetLogin()
		processedEvent.BaseBranch = gitEvent.GetRef()
		processedEvent.EventType = event.TriggerTarget.String()
		processedEvent.HeadBranch = processedEvent.BaseBranch // in push events Head Branch is the same as Basebranch
		processedEvent.BaseURL = gitEvent.GetRepo().GetHTMLURL()
		processedEvent.HeadURL = processedEvent.BaseURL // in push events Head URL is the same as BaseURL
		v.userType = gitEvent.GetSender().GetType()
	case *github.PullRequestEvent:
		processedEvent.Repository = gitEvent.GetRepo().GetName()
		if gitEvent.GetRepo() == nil {
			return nil, errors.New("error parsing payload the repository should not be nil")
		}
		processedEvent.Organization = gitEvent.GetRepo().Owner.GetLogin()
		processedEvent.DefaultBranch = gitEvent.GetRepo().GetDefaultBranch()
		processedEvent.SHA = gitEvent.GetPullRequest().Head.GetSHA()
		processedEvent.URL = gitEvent.GetRepo().GetHTMLURL()
		processedEvent.BaseBranch = gitEvent.GetPullRequest().Base.GetRef()
		processedEvent.HeadBranch = gitEvent.GetPullRequest().Head.GetRef()
		processedEvent.BaseURL = gitEvent.GetPullRequest().Base.GetRepo().GetHTMLURL()
		processedEvent.HeadURL = gitEvent.GetPullRequest().Head.GetRepo().GetHTMLURL()
		// Attribute a push to the user who pushed, so a trusted maintainer
		// updating a fork pull request authorizes the run. Every other action
		// keeps the pull request author.
		sender := gitEvent.GetPullRequest().GetUser()
		if gitEvent.GetAction() == "synchronize" {
			if actor := gitEvent.GetSender(); actor.GetLogin() != "" {
				sender = actor
			}
		}
		v.userType = sender.GetType()
		processedEvent.Sender = sender.GetLogin()
		processedEvent.EventType = event.EventType

		if gitEvent.Action != nil && provider.Valid(*gitEvent.Action, pullRequestLabelEvent) {
			processedEvent.EventType = string(triggertype.PullRequestLabeled)
		}

		if gitEvent.GetAction() == "closed" {
			processedEvent.TriggerTarget = triggertype.PullRequestClosed
		}

		processedEvent.PullRequestNumber = gitEvent.GetPullRequest().GetNumber()
		processedEvent.PullRequestTitle = gitEvent.GetPullRequest().GetTitle()
		// getting the repository ids of the base and head of the pull request
		// to scope the token to
		v.RepositoryIDs = []int64{
			gitEvent.GetPullRequest().GetBase().GetRepo().GetID(),
		}
		for _, label := range gitEvent.GetPullRequest().Labels {
			processedEvent.PullRequestLabel = append(processedEvent.PullRequestLabel, label.GetName())
		}
	case *github.ReleaseEvent:
		processedEvent, err = v.handleReleaseEvent(ctx, gitEvent, processedEvent)
		if err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("this event is not supported")
	}

	// check before overriding the value for TriggerTarget
	if processedEvent.TriggerTarget == "" {
		processedEvent.TriggerTarget = event.TriggerTarget
	}
	processedEvent.Provider.Token = event.Provider.Token

	return processedEvent, nil
}

// setPushRerequestHeadURL falls back to the repository URL for the head URL.
// GitHub does not send a repository inside the check_suite of a check_run or
// check_suite event, and a push always happens on the repository itself.
func setPushRerequestHeadURL(runevent *info.Event) {
	if runevent.HeadURL == "" {
		runevent.HeadURL = runevent.URL
	}
}

func (v *Provider) handleReRequestEvent(ctx context.Context, event *github.CheckRunEvent) (*info.Event, error) {
	runevent := info.NewEvent()
	if event.GetRepo() == nil {
		return nil, errors.New("error parsing payload the repository should not be nil")
	}
	checkRun := event.GetCheckRun()
	checkSuite := checkRun.GetCheckSuite()

	runevent.Organization = event.GetRepo().GetOwner().GetLogin()
	runevent.Repository = event.GetRepo().GetName()
	runevent.URL = event.GetRepo().GetHTMLURL()
	runevent.DefaultBranch = event.GetRepo().GetDefaultBranch()
	runevent.SHA = checkSuite.GetHeadSHA()
	runevent.HeadBranch = checkSuite.GetHeadBranch()
	runevent.HeadURL = checkSuite.GetRepository().GetHTMLURL()
	v.setReRequestSender(runevent, event.GetSender())

	pr, err := selectSinglePullRequestFromPayload(checkSuite.PullRequests, "check_run")
	if err != nil {
		return nil, err
	}
	if pr != nil {
		runevent.PullRequestNumber = pr.GetNumber()
		runevent.TriggerTarget = triggertype.PullRequest
		v.Logger.Infof("Recheck of PR %s/%s#%d has been requested", runevent.Organization, runevent.Repository, runevent.PullRequestNumber)
		return v.getPullRequest(ctx, runevent)
	}

	pr, err = selectSinglePullRequestFromPayload(checkRun.PullRequests, "check_run")
	if err != nil {
		return nil, err
	}
	if pr != nil {
		runevent.PullRequestNumber = pr.GetNumber()
		runevent.TriggerTarget = triggertype.PullRequest
		v.Logger.Infof("Recheck of PR %s/%s#%d has been requested (from check_run)", runevent.Organization, runevent.Repository, runevent.PullRequestNumber)
		return v.getPullRequest(ctx, runevent)
	}

	// If head_branch is null, try to find a PR by SHA before assuming push.
	if runevent.HeadBranch == "" && runevent.SHA != "" {
		pr, err := v.resolveReRequestPullRequest(ctx, runevent)
		if err != nil {
			return nil, fmt.Errorf("cannot determine pull request for check_run rerequest and SHA %s: %w", runevent.SHA, err)
		}
		if pr != nil {
			runevent.PullRequestNumber = pr.GetNumber()
			runevent.TriggerTarget = triggertype.PullRequest
			v.Logger.Infof("Recheck of PR %s/%s#%d has been requested (resolved from SHA)", runevent.Organization, runevent.Repository, runevent.PullRequestNumber)
			return v.populateRunEventFromPullRequest(runevent, pr), nil
		}
	}
	if runevent.HeadBranch == "" {
		return nil, fmt.Errorf("cannot determine branch for check_run rerequest: head_branch is null and no associated PR found for SHA %s", runevent.SHA)
	}
	runevent.BaseBranch = runevent.HeadBranch
	setPushRerequestHeadURL(runevent)
	runevent.BaseURL = runevent.HeadURL
	runevent.EventType = "push"
	v.RepositoryIDs = []int64{event.GetRepo().GetID()}
	return runevent, nil
}

func (v *Provider) handleCheckSuites(ctx context.Context, event *github.CheckSuiteEvent) (*info.Event, error) {
	runevent := info.NewEvent()
	if event.GetRepo() == nil {
		return nil, errors.New("error parsing payload the repository should not be nil")
	}
	runevent.Organization = event.GetRepo().GetOwner().GetLogin()
	runevent.Repository = event.GetRepo().GetName()
	runevent.URL = event.GetRepo().GetHTMLURL()
	runevent.DefaultBranch = event.GetRepo().GetDefaultBranch()
	runevent.SHA = event.GetCheckSuite().GetHeadSHA()
	runevent.HeadBranch = event.GetCheckSuite().GetHeadBranch()
	runevent.HeadURL = event.GetCheckSuite().GetRepository().GetHTMLURL()
	v.setReRequestSender(runevent, event.GetSender())
	// If we don't have a pull_request in this it probably mean a push
	// we are not able to know which
	if len(event.GetCheckSuite().PullRequests) == 0 {
		// If head_branch is null, try to find a PR by SHA before assuming push
		if runevent.HeadBranch == "" && runevent.SHA != "" {
			pr, err := v.resolveReRequestPullRequest(ctx, runevent)
			if err != nil {
				return nil, fmt.Errorf("cannot determine pull request for check_suite rerequest and SHA %s: %w", runevent.SHA, err)
			}
			if pr != nil {
				runevent.PullRequestNumber = pr.GetNumber()
				runevent.TriggerTarget = triggertype.PullRequest
				v.Logger.Infof("Rerun of all checks on PR %s/%s#%d has been requested (resolved from SHA)", runevent.Organization, runevent.Repository, runevent.PullRequestNumber)
				return v.populateRunEventFromPullRequest(runevent, pr), nil
			}
		}
		if runevent.HeadBranch == "" {
			return nil, fmt.Errorf("cannot determine branch for check_suite rerequest: head_branch is null and no associated PR found for SHA %s", runevent.SHA)
		}
		runevent.BaseBranch = runevent.HeadBranch
		setPushRerequestHeadURL(runevent)
		runevent.BaseURL = runevent.HeadURL
		runevent.EventType = "push"
		runevent.TriggerTarget = "push"
		v.RepositoryIDs = []int64{event.GetRepo().GetID()}
		return runevent, nil
	}
	pr, err := selectSinglePullRequestFromPayload(event.GetCheckSuite().PullRequests, "check_suite")
	if err != nil {
		return nil, err
	}
	runevent.PullRequestNumber = pr.GetNumber()
	runevent.TriggerTarget = triggertype.PullRequest
	v.Logger.Infof("Rerun of all check on PR %s/%s#%d has been requested", runevent.Organization, runevent.Repository, runevent.PullRequestNumber)
	return v.getPullRequest(ctx, runevent)
}

const (
	errSHANotProvided        = "a SHA is required in `/ok-to-test` comments, but none was provided"
	errSHANotProvidedComment = "The `/ok-to-test` needs to be followed by a SHA to verify which commit to test. Try again with:\n\n`/ok-to-test %s`"
	errSHAPrefixMismatch     = "the SHA provided in the `/ok-to-test` comment (`%s`) is not a prefix of the pull request's HEAD SHA (`%s`)"
	errSHANotMatch           = "the SHA provided in the `/ok-to-test` comment (`%s`) does not match the pull request's HEAD SHA (`%s`)"
)

func (v *Provider) handleIssueCommentEvent(ctx context.Context, event *github.IssueCommentEvent, runevent *info.Event) (*info.Event, error) {
	action := "recheck"
	runevent.Organization = event.GetRepo().GetOwner().GetLogin()
	runevent.Repository = event.GetRepo().GetName()
	runevent.Sender = event.GetSender().GetLogin()
	runevent.URL = event.GetRepo().GetHTMLURL()
	// Always set the trigger target as pull_request on issue comment events
	runevent.TriggerTarget = triggertype.PullRequest
	if !event.GetIssue().IsPullRequest() {
		return info.NewEvent(), fmt.Errorf("issue comment is not coming from a pull_request")
	}
	v.userType = event.GetSender().GetType()
	runevent.PullRequestNumber = event.GetIssue().GetNumber()

	repo, repoErr := MatchEventURLRepo(ctx, v.Run, runevent, "")
	if repoErr != nil {
		return nil, repoErr
	}
	if repo == nil {
		return nil, fmt.Errorf("no repository found matching URL: %s", runevent.URL)
	}

	// if v.ghClient is nil, then it means that it's Github webhook and client is not initialized yet
	// because we initialize the client above only for github app events.
	if v.ghClient == nil {
		err := v.initGitHubWebhookClient(ctx, runevent, repo)
		if err != nil {
			return nil, fmt.Errorf("cannot initialize GitHub webhook client: %w", err)
		}
	}

	v.Logger.Infof("issue_comment: pipelinerun %s on %s/%s#%d has been requested", action, runevent.Organization, runevent.Repository, runevent.PullRequestNumber)
	processedEvent, err := v.getPullRequest(ctx, runevent)
	if err != nil {
		return nil, err
	}

	gitOpsCommentPrefix := provider.GetGitOpsCommentPrefix(repo)

	opscomments.SetEventTypeAndTargetPR(runevent, event.GetComment().GetBody(), gitOpsCommentPrefix)

	commentBody := event.GetComment().GetBody()
	if opscomments.IsOkToTestComment(commentBody, gitOpsCommentPrefix) && v.pacInfo.RequireOkToTestSHA {
		shaFromCommentRaw := opscomments.GetSHAFromOkToTestComment(commentBody, gitOpsCommentPrefix)
		if shaFromCommentRaw == "" {
			v.Logger.Errorf(errSHANotProvided)
			if err := v.CreateComment(ctx, runevent, fmt.Sprintf(errSHANotProvidedComment, processedEvent.SHA), ""); err != nil {
				v.Logger.Errorf("failed to create comment: %v", err)
			}
			return info.NewEvent(), errors.New(errSHANotProvided)
		}
		shaFromComment := strings.ToLower(shaFromCommentRaw)
		prSHALower := strings.ToLower(processedEvent.SHA)
		shaLen := len(shaFromCommentRaw)

		// Validate SHA-1 based on length:
		// - Short SHAs (< 40 chars): must be a prefix of PR HEAD SHA
		// - Full SHA-1 (40 chars): must match exactly
		if shaLen < 40 {
			// Short SHA: verify it's a valid prefix
			if !strings.HasPrefix(prSHALower, shaFromComment) {
				msg := fmt.Sprintf(errSHAPrefixMismatch, shaFromCommentRaw, processedEvent.SHA)
				v.Logger.Errorf(msg)
				if err := v.CreateComment(ctx, runevent, msg, ""); err != nil {
					v.Logger.Errorf("failed to create comment: %v", err)
				}
				return info.NewEvent(), fmt.Errorf(errSHAPrefixMismatch, shaFromCommentRaw, processedEvent.SHA)
			}
		} else if shaLen == 40 {
			// Full SHA-1: verify exact match
			if prSHALower != shaFromComment {
				msg := fmt.Sprintf(errSHANotMatch, shaFromCommentRaw, processedEvent.SHA)
				v.Logger.Errorf(msg)
				if err := v.CreateComment(ctx, runevent, msg, ""); err != nil {
					v.Logger.Errorf("failed to create comment: %v", err)
				}
				return info.NewEvent(), fmt.Errorf(errSHANotMatch, shaFromCommentRaw, processedEvent.SHA)
			}
		}
	}

	return processedEvent, nil
}

func (v *Provider) handleCommitCommentEvent(ctx context.Context, event *github.CommitCommentEvent) (*info.Event, error) {
	action := "push"
	runevent := info.NewEvent()
	if event.GetRepo() == nil {
		return nil, errors.New("error parsing payload the repository should not be nil")
	}
	runevent.Organization = event.GetRepo().GetOwner().GetLogin()
	runevent.Repository = event.GetRepo().GetName()
	runevent.Sender = event.GetSender().GetLogin()
	v.userType = event.GetSender().GetType()
	runevent.URL = event.GetRepo().GetHTMLURL()
	runevent.SHA = event.GetComment().GetCommitID()
	runevent.HeadURL = runevent.URL
	runevent.BaseURL = runevent.HeadURL
	runevent.TriggerTarget = triggertype.Push
	v.userType = event.GetSender().GetType()
	v.RepositoryIDs = []int64{event.GetRepo().GetID()}

	repo, err := MatchEventURLRepo(ctx, v.Run, runevent, "")
	if err != nil {
		return nil, err
	}
	if repo == nil {
		return nil, fmt.Errorf("no repository found matching URL: %s", runevent.URL)
	}

	gitOpsCommentPrefix := provider.GetGitOpsCommentPrefix(repo)

	opscomments.SetEventTypeAndTargetPR(runevent, event.GetComment().GetBody(), gitOpsCommentPrefix)

	defaultBranch := event.GetRepo().GetDefaultBranch()
	// Set Event.Repository.DefaultBranch as default branch to runevent.HeadBranch, runevent.BaseBranch

	commit, _, err := v.Client().Git.GetCommit(ctx, runevent.Organization, runevent.Repository, runevent.SHA)
	if err != nil {
		return runevent, fmt.Errorf("error getting commit %s: %w", runevent.SHA, err)
	}

	// as we're going to make GetCommit API again in GetCommitInfo func, it will be cached in provider
	// so that we're wasting one API call
	v.commitInfo = commit

	// when the commit is a merge commit, either email is 'noreply@github.com' or name is 'web-flow'
	isMergeCommit := commit.GetCommitter().GetEmail() == githubNoreplyEmail ||
		commit.GetCommitter().GetName() == githubWebFlowUser

	prs, err := v.getPullRequestsWithCommit(ctx, runevent.SHA, runevent.Organization, runevent.Repository, isMergeCommit)
	if err != nil {
		v.Logger.Warnf("Error getting pull requests associated with the commit in this commit comment event: %v", err)
	}
	if len(prs) > 0 {
		runevent.PullRequestNumber = prs[0].GetNumber()
	}

	runevent.HeadBranch, runevent.BaseBranch = defaultBranch, defaultBranch
	var (
		branchName string
		prName     string
		tagName    string
	)

	// If it is a /test or /retest comment with pipelinerun name figure out the pipelinerun name
	if opscomments.IsTestRetestComment(event.GetComment().GetBody(), gitOpsCommentPrefix) {
		prName, branchName, tagName, err = provider.GetPipelineRunAndBranchOrTagNameFromTestComment(event.GetComment().GetBody(), gitOpsCommentPrefix)
		if err != nil {
			return runevent, err
		}
		runevent.TargetTestPipelineRun = prName
	}
	// Check for /cancel comment
	if opscomments.IsCancelComment(event.GetComment().GetBody(), gitOpsCommentPrefix) {
		action = "cancellation"
		prName, branchName, tagName, err = provider.GetPipelineRunAndBranchOrTagNameFromCancelComment(event.GetComment().GetBody(), gitOpsCommentPrefix)
		if err != nil {
			return runevent, err
		}
		runevent.CancelPipelineRuns = true
		runevent.TargetCancelPipelineRun = prName
	}

	if tagName != "" {
		tagPath := fmt.Sprintf("refs/tags/%s", tagName)
		// here in GitHub TAG_SHA and the commit which is tagged for a tag are different
		// so we need to get the ref for the tag and then get the tag object to get the tag SHA
		ref, _, err := wrapAPI(v, "get_ref", func() (*github.Reference, *github.Response, error) {
			return v.Client().Git.GetRef(ctx, runevent.Organization, runevent.Repository, tagPath)
		})
		if err != nil {
			return runevent, fmt.Errorf("error getting ref for tag %s: %w", tagName, err)
		}

		tagSha := ""

		switch ref.GetObject().GetType() {
		case "tag":
			// annotated tag - get the tag object to resolve the commit SHA
			tag, _, err := wrapAPI(v, "get_tag", func() (*github.Tag, *github.Response, error) {
				return v.Client().Git.GetTag(ctx, runevent.Organization, runevent.Repository, ref.GetObject().GetSHA())
			})
			if err != nil {
				return runevent, fmt.Errorf("error getting tag %s: %w", tagName, err)
			}
			tagSha = tag.GetObject().GetSHA()
		case "commit":
			// lightweight tag - ref contains the commit SHA directly.
			// trying to get the tag object would return an error.
			tagSha = ref.GetObject().GetSHA()
		default:
			return runevent, fmt.Errorf("invalid object type for tag %s: %s", tagName, ref.GetObject().GetType())
		}

		if tagSha != runevent.SHA {
			return runevent, fmt.Errorf("provided SHA %s is not the tagged commit for the tag %s", runevent.SHA, tagName)
		}
		runevent.HeadBranch = tagPath
		runevent.BaseBranch = tagPath
		return runevent, nil
	}

	// If no branch is specified in GitOps comments, use runevent.HeadBranch
	if branchName == "" {
		branchName = runevent.HeadBranch
	} else {
		comparison, _, err := wrapAPI(v, "compare_refs", func() (*github.CommitsComparison, *github.Response, error) {
			return v.Client().Repositories.CompareCommits(ctx, runevent.Organization, runevent.Repository, branchName, runevent.SHA, &github.ListOptions{})
		})
		if err != nil {
			return runevent, fmt.Errorf("error comparing refs %s and %s: branch name may not be valid: %w", branchName, runevent.SHA, err)
		}

		// the commit SHA is compared with the branch name provided in the comment where branch is the base and commit is head in comparison
		// so if the commit is old the status will be behind and it its HEAD of the branch then the status will be identical
		// so we will allow this only in this two status type of comparison otherwise if status is ahead, divergent then this commit is not part of the branch.
		// Question: why this approach is take? because if we get the branch and check history it will need more API calls for paged response to compare
		// whether this commit is part of the branch or not.
		if comparison.GetStatus() != "behind" && comparison.GetStatus() != "identical" {
			return runevent, fmt.Errorf("provided SHA %s is not part of the branch %s", runevent.SHA, branchName)
		}
	}

	// Finally update branch information to runevent.HeadBranch and runevent.BaseBranch
	runevent.HeadBranch = branchName
	runevent.BaseBranch = branchName

	v.Logger.Infof("github commit_comment: pipelinerun %s on %s/%s#%s has been requested", action, runevent.Organization, runevent.Repository, runevent.SHA)
	return runevent, nil
}

func (v *Provider) handleReleaseEvent(ctx context.Context, event *github.ReleaseEvent, runevent *info.Event) (*info.Event, error) {
	if event.GetRepo() == nil {
		return nil, errors.New("error parsing payload the repository should not be nil")
	}
	runevent.Organization = event.GetRepo().GetOwner().GetLogin()
	runevent.Repository = event.GetRepo().GetName()
	runevent.URL = event.GetRepo().GetHTMLURL()
	runevent.Sender = event.GetSender().GetLogin()
	v.userType = event.GetSender().GetType()
	runevent.HeadURL = runevent.URL
	runevent.BaseURL = runevent.HeadURL
	runevent.TriggerTarget = triggertype.Release
	runevent.EventType = triggertype.Release.String()
	runevent.DefaultBranch = event.GetRepo().GetDefaultBranch()
	runevent.ReleaseBody = event.GetRelease().GetBody()
	v.RepositoryIDs = []int64{event.GetRepo().GetID()}

	repo, repoErr := MatchEventURLRepo(ctx, v.Run, runevent, "")
	if repoErr != nil {
		return nil, repoErr
	}
	if repo == nil {
		return nil, fmt.Errorf("no repository found matching URL: %s", runevent.URL)
	}

	// if v.ghClient is nil, then it means that it's Github webhook and client is not initialized yet
	// because we initialize the client above only for github app events.
	if v.ghClient == nil {
		err := v.initGitHubWebhookClient(ctx, runevent, repo)
		if err != nil {
			return nil, fmt.Errorf("cannot initialize GitHub webhook client: %w", err)
		}
	}

	tagName := event.GetRelease().GetTagName()
	tagPath := fmt.Sprintf("refs/tags/%s", tagName)
	// here in GitHub TAG_SHA and the commit which is tagged for a tag are different
	// so we need to get the ref for the tag and then get the tag object to get the tag SHA
	ref, _, err := wrapAPI(v, "get_ref", func() (*github.Reference, *github.Response, error) {
		return v.Client().Git.GetRef(ctx, runevent.Organization, runevent.Repository, tagPath)
	})
	if err != nil {
		return runevent, fmt.Errorf("error getting ref for tag %s: %w", tagName, err)
	}

	switch ref.GetObject().GetType() {
	case "tag":
		// annotated tag - get the tag object to resolve the commit SHA
		tag, _, err := wrapAPI(v, "get_tag", func() (*github.Tag, *github.Response, error) {
			return v.Client().Git.GetTag(ctx, runevent.Organization, runevent.Repository, ref.GetObject().GetSHA())
		})
		if err != nil {
			return runevent, fmt.Errorf("error getting tag %s: %w", tagName, err)
		}
		runevent.SHA = tag.GetObject().GetSHA()
	case "commit":
		// lightweight tag - ref contains the commit SHA directly.
		// trying to get the tag object would return an error.
		runevent.SHA = ref.GetObject().GetSHA()
	default:
		return runevent, fmt.Errorf("invalid object type for tag %s: %s", tagName, ref.GetObject().GetType())
	}

	runevent.HeadBranch = tagPath
	runevent.BaseBranch = tagPath

	v.Logger.Infof("github release: pipelineruns on %s/%s#%s has been requested", runevent.Organization, runevent.Repository, runevent.SHA)
	return runevent, nil
}

func MatchEventURLRepo(ctx context.Context, cs *params.Run, event *info.Event, ns string) (*v1alpha1.Repository, error) {
	// Read through cs.ListRepositories so this path benefits from the cached
	// repository lister when one is configured, matching matcher.MatchEventURLRepo.
	repoItems, err := cs.ListRepositories(ctx, ns)
	if err != nil {
		return nil, err
	}

	event.URL = strings.TrimSuffix(event.URL, "/")
	sort.RepositorySortByCreationOldestTime(repoItems)

	for _, repo := range repoItems {
		repo.Spec.URL = strings.TrimSuffix(repo.Spec.URL, "/")
		if repo.Spec.URL == event.URL {
			return &repo, nil
		}
	}

	return nil, nil
}
