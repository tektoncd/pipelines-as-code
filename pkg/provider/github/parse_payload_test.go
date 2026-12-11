package github

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/jonboulle/clockwork"
	"gotest.tools/v3/assert"
	"gotest.tools/v3/env"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	rtesting "knative.dev/pkg/reconciler/testing"

	"github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/keys"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/v1alpha1"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params/clients"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params/info"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params/settings"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params/triggertype"
	testclient "github.com/openshift-pipelines/pipelines-as-code/pkg/test/clients"
	ghtesthelper "github.com/openshift-pipelines/pipelines-as-code/pkg/test/github"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/test/logger"
)

// script kiddies, don't get too excited, this has been randomly generated with random words.
const fakePrivateKey = `-----BEGIN RSA PRIVATE KEY-----
MIICXAIBAAKBgQC6GorZBeri0eVERMZQDFh5E1RMPjFk9AevaWr27yJse6eiUlos
gY2L2vcZKLOrdvVR+TLLapIMFfg1E1qVr1iTHP3IiSCs1uW6NKDmxEQc9Uf/fG9c
i56tGmTVxLkC94AvlVFmgxtWfHdP3lF2O0EcfRyIi6EIbGkWDqWQVEQG2wIDAQAB
AoGAaKOd6FK0dB5Si6Uj4ERgxosAvfHGMh4n6BAc7YUd1ONeKR2myBl77eQLRaEm
DMXRP+sfDVL5lUQRED62ky1JXlDc0TmdLiO+2YVyXI5Tbej0Q6wGVC25/HedguUX
fw+MdKe8jsOOXVRLrJ2GfpKZ2CmOKGTm/hyrFa10TmeoTxkCQQDa4fvqZYD4vOwZ
CplONnVk+PyQETj+mAyUiBnHEeLpztMImNLVwZbrmMHnBtCNx5We10oCLW+Qndfw
Xi4LgliVAkEA2amSV+TZiUVQmm5j9yzon0rt1FK+cmVWfRS/JAUXyvl+Xh/J+7Gu
QzoEGJNAnzkUIZuwhTfNRWlzURWYA8BVrwJAZFQhfJd6PomaTwAktU0REm9ulTrP
vSNE4PBhoHX6ZOGAqfgi7AgIfYVPm+3rupE5a82TBtx8vvUa/fqtcGkW4QJAaL9t
WPUeJyx/XMJxQzuOe1JA4CQt2LmiBLHeRoRY7ephgQSFXKYmed3KqNT8jWOXp5DY
Q1QWaigUQdpFfNCrqwJBANLgWaJV722PhQXOCmR+INvZ7ksIhJVcq/x1l2BYOLw2
QsncVExbMiPa9Oclo5qLuTosS8qwHm1MJEytp3/SkB8=
-----END RSA PRIVATE KEY-----`

var sampleRepo = &github.Repository{
	Owner: &github.User{
		Login: new("owner"),
	},
	Name:          new("reponame"),
	DefaultBranch: new("main"),
	HTMLURL:       new("https://github.com/owner/repo"),
}

var testInstallationID = int64(1)

var samplePRevent = github.PullRequestEvent{
	PullRequest: &github.PullRequest{
		Head: &github.PullRequestBranch{
			SHA: new("sampleHeadsha"),
			Ref: new("headred"),
		},
		Base: &github.PullRequestBranch{
			SHA: new("basesha"),
			Ref: new("baseref"),
		},
		User: &github.User{
			Login: new("user"),
			Type:  new("Bot"),
		},
		Title: new("my first PR"),
	},
	Repo: sampleRepo,
}

func githubSHA256Signature(secret string, payload []byte) string {
	hm := hmac.New(sha256.New, []byte(secret))
	hm.Write(payload)
	return "sha256=" + hex.EncodeToString(hm.Sum(nil))
}

var samplePR = github.PullRequest{
	Number:  new(54321),
	State:   new("open"),
	HTMLURL: new("https://github.com/owner/reponame/pull/54321"),
	Head: &github.PullRequestBranch{
		SHA: new("samplePRsha"),
		Ref: new("feature-branch"),
		Repo: &github.Repository{
			Owner: &github.User{
				Login: new("owner"),
			},
			Name:    new("reponame"),
			HTMLURL: new("https://github.com/owner/reponame"),
		},
	},
	Base: &github.PullRequestBranch{
		Ref:  new("main"),
		SHA:  new("samplePRsha"),
		Repo: sampleRepo,
	},
	User: &github.User{
		Login: new("contributor"),
	},
	Title: new("my first PR"),
}

var samplePRAnother = github.PullRequest{
	Number:  new(54321),
	State:   new("open"),
	HTMLURL: new("https://github.com/owner/reponame/pull/54321"),
	Head: &github.PullRequestBranch{
		SHA: new("samplePRshanew"),
		Ref: new("feature-branch"),
		Repo: &github.Repository{
			Owner: &github.User{
				Login: new("owner"),
			},
			Name:    new("reponame"),
			HTMLURL: new("https://github.com/owner/reponame"),
		},
	},
	Base: &github.PullRequestBranch{
		Ref:  new("main"),
		Repo: sampleRepo,
	},
	User:  &github.User{Login: new("contributor")},
	Title: new("my first PR"),
}

func TestGetPullRequestsWithCommit(t *testing.T) {
	apiHitCount := 0
	tests := []struct {
		name          string
		sha           string
		org           string
		repo          string
		hasClient     bool
		mockAPIs      map[string]func(rw http.ResponseWriter, r *http.Request)
		wantPRsCount  int
		isMergeCommit bool
		wantErr       bool
	}{
		{
			name:      "nil client returns error",
			sha:       "abc123",
			org:       "testorg",
			repo:      "testrepo",
			hasClient: false,
			wantErr:   true,
		},
		{
			name:      "empty sha returns error",
			sha:       "",
			org:       "testorg",
			repo:      "testrepo",
			hasClient: true,
			wantErr:   true,
		},
		{
			name:      "empty org returns error",
			sha:       "abc123",
			org:       "",
			repo:      "testrepo",
			hasClient: true,
			wantErr:   true,
		},
		{
			name:      "empty repo returns error",
			sha:       "abc123",
			org:       "testorg",
			repo:      "",
			hasClient: true,
			wantErr:   true,
		},
		{
			name:      "api error unauthorized",
			sha:       "abc123",
			org:       "testorg",
			repo:      "testrepo",
			hasClient: true,
			mockAPIs: map[string]func(rw http.ResponseWriter, r *http.Request){
				"/repos/testorg/testrepo/commits/abc123/pulls": func(rw http.ResponseWriter, r *http.Request) {
					assert.Equal(t, r.Method, http.MethodGet)
					fmt.Fprint(rw, http.StatusUnauthorized)
					fmt.Fprint(rw, `{"message": "Unauthorized"}`)
				},
			},
			wantErr: true,
		},
		{
			name:      "commit is part of one PR only",
			sha:       "abc123",
			org:       "testorg",
			repo:      "testrepo",
			hasClient: true,
			mockAPIs: map[string]func(rw http.ResponseWriter, r *http.Request){
				"/repos/testorg/testrepo/commits/abc123/pulls": func(rw http.ResponseWriter, r *http.Request) {
					assert.Equal(t, r.Method, http.MethodGet)
					fmt.Fprint(rw, `[{"number": 42, "state": "closed"}]`)
				},
			},
			wantPRsCount: 1,
			wantErr:      false,
		},
		{
			name:      "commit is not part of any PR",
			sha:       "xyz789",
			org:       "testorg",
			repo:      "testrepo",
			hasClient: true,
			mockAPIs: map[string]func(rw http.ResponseWriter, r *http.Request){
				"/repos/testorg/testrepo/commits/xyz789/pulls": func(rw http.ResponseWriter, r *http.Request) {
					assert.Equal(t, r.Method, http.MethodGet)
					fmt.Fprint(rw, `[]`)
				},
			},
			wantErr: false,
		},
		{
			name:      "commit is included in multiple PRs",
			sha:       "abc123",
			org:       "testorg",
			repo:      "testrepo",
			hasClient: true,
			mockAPIs: map[string]func(rw http.ResponseWriter, r *http.Request){
				"/repos/testorg/testrepo/commits/abc123/pulls": func(rw http.ResponseWriter, r *http.Request) {
					assert.Equal(t, r.Method, http.MethodGet)
					fmt.Fprint(rw, `[{"number": 41, "state": "closed"}, {"number": 42, "state": "open"}]`)
				},
			},
			wantPRsCount: 2,
			wantErr:      false,
		},
		{
			name:      "commit is included in multiple PRs with pagination",
			sha:       "abc123",
			org:       "testorg",
			repo:      "testrepo",
			hasClient: true,
			mockAPIs: map[string]func(rw http.ResponseWriter, r *http.Request){
				"/repos/testorg/testrepo/commits/abc123/pulls": func(rw http.ResponseWriter, r *http.Request) {
					assert.Equal(t, r.Method, http.MethodGet)
					page := r.URL.Query().Get("page")
					switch page {
					case "", "1":
						// First page with closed PRs
						rw.Header().Set("Link", `<https://api.github.com/repos/testorg/testrepo/commits/abc123/pulls?page=2>; rel="next"`)
						fmt.Fprint(rw, `[{"number": 41, "state": "closed"}]`)
					case "2":
						// Second page with open PR
						fmt.Fprint(rw, `[{"number": 42, "state": "open"}]`)
					}
				},
			},
			wantPRsCount: 2,
			wantErr:      false,
		},
		{
			name:      "commit is part of one PR and is a merge commit",
			sha:       "abc123",
			org:       "testorg",
			repo:      "testrepo",
			hasClient: true,
			mockAPIs: map[string]func(rw http.ResponseWriter, r *http.Request){
				"/repos/testorg/testrepo/commits/abc123/pulls": func(rw http.ResponseWriter, r *http.Request) {
					assert.Equal(t, r.Method, http.MethodGet)
					apiHitCount++
					if apiHitCount == 3 {
						fmt.Fprint(rw, `[{"number": 42, "state": "closed"}]`)
					} else {
						fmt.Fprint(rw, `[]`)
					}
				},
			},
			wantPRsCount:  1,
			isMergeCommit: true,
			wantErr:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _ := rtesting.SetupFakeContext(t)

			var provider *Provider
			if tt.hasClient {
				fakeclient, mux, _, teardown := ghtesthelper.SetupGH()
				defer teardown()

				// Register API endpoints
				for pattern, handler := range tt.mockAPIs {
					mux.HandleFunc(pattern, handler)
				}

				logger, _ := logger.GetLogger()
				provider = &Provider{
					ghClient: fakeclient,
					Logger:   logger,
				}
			} else {
				logger, _ := logger.GetLogger()
				provider = &Provider{
					Logger: logger,
				}
			}

			// Inject a fake clock for merge commit tests to avoid real backoff delays
			if tt.isMergeCommit {
				fc := clockwork.NewFakeClock()
				provider.clock = fc
				go func() {
					for i := range maxRetriesForMergeCommit {
						fc.BlockUntilContext(ctx, 1) //nolint:errcheck
						fc.Advance(time.Duration(1<<uint(i)) * time.Second)
					}
				}()
			}

			prs, err := provider.getPullRequestsWithCommit(ctx, tt.sha, tt.org, tt.repo, tt.isMergeCommit)
			assert.Equal(t, err != nil, tt.wantErr)
			assert.Equal(t, len(prs), tt.wantPRsCount)

			if tt.isMergeCommit {
				assert.Equal(t, apiHitCount, 3)
			}

			if tt.wantErr && err != nil {
				// Verify error messages for validation cases
				switch {
				case tt.sha == "":
					assert.ErrorContains(t, err, "sha cannot be empty")
				case tt.org == "":
					assert.ErrorContains(t, err, "organization cannot be empty")
				case tt.repo == "":
					assert.ErrorContains(t, err, "repository cannot be empty")
				case !tt.hasClient:
					assert.ErrorContains(t, err, "github client is not initialized")
				}
			}
		})
	}
}

func TestFindOpenPullRequestBySHA(t *testing.T) {
	tests := []struct {
		name         string
		sha          string
		setup        func(t *testing.T, mux *http.ServeMux)
		wantPRNumber int
		wantErr      string
	}{
		{
			name: "single matching open PR",
			sha:  "forkPRsha",
			setup: func(t *testing.T, mux *http.ServeMux) {
				t.Helper()
				mux.HandleFunc("/repos/owner/reponame/pulls", func(rw http.ResponseWriter, _ *http.Request) {
					fmt.Fprint(rw, `[
						{"number": 101, "state": "open", "head": {"sha": "otherSHA"}},
						{"number": 202, "state": "open", "head": {"sha": "forkPRsha"}}
					]`)
				})
			},
			wantPRNumber: 202,
		},
		{
			name: "multiple matching open PRs across pages returns ambiguity error",
			sha:  "ambiguousSHA",
			setup: func(t *testing.T, mux *http.ServeMux) {
				t.Helper()
				mux.HandleFunc("/repos/owner/reponame/pulls", func(rw http.ResponseWriter, r *http.Request) {
					switch r.URL.Query().Get("page") {
					case "", "1":
						rw.Header().Set("Link", `<https://api.github.com/repos/owner/reponame/pulls?page=2>; rel="next"`)
						fmt.Fprint(rw, `[{"number": 101, "state": "open", "head": {"sha": "ambiguousSHA"}}]`)
					case "2":
						fmt.Fprint(rw, `[{"number": 202, "state": "open", "head": {"sha": "ambiguousSHA"}}]`)
					default:
						t.Fatalf("unexpected page %q", r.URL.Query().Get("page"))
					}
				})
			},
			wantErr: "found 2 open pull requests associated with the commit",
		},
		{
			name: "matching open PR after ten pages",
			sha:  "lateSHA",
			setup: func(t *testing.T, mux *http.ServeMux) {
				t.Helper()
				mux.HandleFunc("/repos/owner/reponame/pulls", func(rw http.ResponseWriter, r *http.Request) {
					page := r.URL.Query().Get("page")
					if page == "" {
						page = "1"
					}
					pageNumber, err := strconv.Atoi(page)
					assert.NilError(t, err)

					switch {
					case pageNumber < 11:
						rw.Header().Set("Link", fmt.Sprintf(`<https://api.github.com/repos/owner/reponame/pulls?page=%d>; rel="next"`, pageNumber+1))
						fmt.Fprintf(rw, `[{"number": %d, "state": "open", "head": {"sha": "otherSHA"}}]`, pageNumber)
					case pageNumber == 11:
						fmt.Fprint(rw, `[{"number": 303, "state": "open", "head": {"sha": "lateSHA"}}]`)
					default:
						t.Fatalf("unexpected page %q", page)
					}
				})
			},
			wantPRNumber: 303,
		},
		{
			name: "matching open PR before and after ten pages returns ambiguity error",
			sha:  "lateAmbiguousSHA",
			setup: func(t *testing.T, mux *http.ServeMux) {
				t.Helper()
				mux.HandleFunc("/repos/owner/reponame/pulls", func(rw http.ResponseWriter, r *http.Request) {
					page := r.URL.Query().Get("page")
					if page == "" {
						page = "1"
					}
					pageNumber, err := strconv.Atoi(page)
					assert.NilError(t, err)

					switch {
					case pageNumber < 11:
						rw.Header().Set("Link", fmt.Sprintf(`<https://api.github.com/repos/owner/reponame/pulls?page=%d>; rel="next"`, pageNumber+1))
						headSHA := "otherSHA"
						if pageNumber == 1 {
							headSHA = "lateAmbiguousSHA"
						}
						fmt.Fprintf(rw, `[{"number": %d, "state": "open", "head": {"sha": %q}}]`, pageNumber, headSHA)
					case pageNumber == 11:
						fmt.Fprint(rw, `[{"number": 303, "state": "open", "head": {"sha": "lateAmbiguousSHA"}}]`)
					default:
						t.Fatalf("unexpected page %q", page)
					}
				})
			},
			wantErr: "found 2 open pull requests associated with the commit",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _ := rtesting.SetupFakeContext(t)
			fakeclient, mux, _, teardown := ghtesthelper.SetupGH()
			defer teardown()

			tt.setup(t, mux)

			logger, _ := logger.GetLogger()
			provider := &Provider{
				ghClient: fakeclient,
				Logger:   logger,
			}

			pr, err := provider.findOpenPullRequestBySHA(ctx, "owner", "reponame", tt.sha)
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}

			assert.NilError(t, err)
			assert.Assert(t, pr != nil)
			assert.Equal(t, tt.wantPRNumber, pr.GetNumber())
		})
	}
}

func TestIsCommitPartOfPullRequest(t *testing.T) {
	tests := []struct {
		name      string
		sha       string
		org       string
		repo      string
		prs       []*github.PullRequest
		wantFound bool
		wantPRNum int
	}{
		{
			name: "commit is part of an open PR",
			sha:  "abc123",
			org:  "testorg",
			repo: "testrepo",
			prs: []*github.PullRequest{
				{
					Number: new(42),
					State:  new("open"),
				},
			},
			wantFound: true,
			wantPRNum: 42,
		},
		{
			name: "commit is part of closed PR only",
			sha:  "abc123",
			org:  "testorg",
			repo: "testrepo",
			prs: []*github.PullRequest{
				{
					Number: new(42),
					State:  new("closed"),
				},
			},
			wantFound: false,
			wantPRNum: 0,
		},
		{
			name:      "commit is not part of any PR",
			sha:       "xyz789",
			org:       "testorg",
			repo:      "testrepo",
			prs:       []*github.PullRequest{},
			wantFound: false,
			wantPRNum: 0,
		},
		{
			name: "multiple PRs but only one is open",
			sha:  "abc123",
			org:  "testorg",
			repo: "testrepo",
			prs: []*github.PullRequest{
				{
					Number: new(41),
					State:  new("closed"),
				},
				{
					Number: new(42),
					State:  new("open"),
				},
				{
					Number: new(43),
					State:  new("closed"),
				},
			},
			wantFound: true,
			wantPRNum: 42,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var provider *Provider
			logger, _ := logger.GetLogger()
			provider = &Provider{
				Logger: logger,
			}

			found, prNum := provider.isCommitPartOfPullRequest(tt.sha, tt.org, tt.repo, tt.prs)

			// Verify results
			assert.Equal(t, found, tt.wantFound)
			assert.Equal(t, prNum, tt.wantPRNum)
		})
	}
}

func TestParsePayLoad(t *testing.T) {
	samplePRNoRepo := samplePRevent
	samplePRNoRepo.Repo = nil
	samplePrEventClosed := samplePRevent
	samplePrEventClosed.Action = new("closed")
	releaseBody := `## Changelog
- Fixed bug #123`

	sampleGhPRs := []*github.PullRequest{
		{
			Number: new(41),
			State:  new("closed"),
		},
		{
			Number: new(42),
			State:  new("open"),
		},
	}
	rerunSender := &github.User{
		Login: new("maintainer"),
		Type:  new("User"),
	}

	samplePRSyncEvent := samplePRevent
	samplePRSyncEvent.Action = new("synchronize")
	samplePRSyncEvent.Sender = rerunSender

	samplePRSyncWithoutSender := samplePRevent
	samplePRSyncWithoutSender.Action = new("synchronize")

	samplePRLabeledEvent := samplePRevent
	samplePRLabeledEvent.Action = new("labeled")
	samplePRLabeledEvent.Sender = rerunSender

	tests := []struct {
		name                       string
		wantErrString              string
		eventType                  string
		payloadEventStruct         any
		jeez                       string
		triggerTarget              string
		githubClient               bool
		muxReplies                 map[string]any
		shaRet                     string
		targetPipelinerun          string
		targetCancelPipelinerun    string
		wantedBranchName           string
		wantedHeadBranch           string
		wantedHeadURL              string
		wantedSender               string
		wantedUserType             string
		wantedTagName              string
		wantedPullRequestNumber    int
		isCancelPipelineRunEnabled bool
		isMergeCommit              bool
		requireOkToTestSHA         bool
		skipPushEventForPRCommits  bool
		objectType                 string
		gitopscommentprefix        string
		wantRepoCRError            bool
		wantRequestSet             bool
		wantedReleaseBody          string
	}{
		{
			name:          "bad/unknown event",
			wantErrString: "unknown X-Github-Event",
			eventType:     "unknown",
			triggerTarget: "unknown",
		},
		{
			name:          "bad/invalid json",
			wantErrString: "invalid character",
			eventType:     "pull_request",
			triggerTarget: "unknown",
			jeez:          "xxxx",
		},
		{
			name:               "bad/not supported",
			wantErrString:      "this event is not supported",
			eventType:          "pull_request_review_comment",
			triggerTarget:      "pull_request",
			payloadEventStruct: github.PullRequestReviewCommentEvent{Action: new("created")},
		},
		{
			name:               "bad/check run only issue recheck supported",
			wantErrString:      "only issue recheck is supported",
			eventType:          "check_run",
			triggerTarget:      "nonopetitrobot",
			payloadEventStruct: github.CheckRunEvent{Action: new("created")},
			githubClient:       true,
		},
		{
			name:               "bad/check run only with github apps",
			wantErrString:      "only supported with github apps",
			eventType:          "check_run",
			triggerTarget:      "pull_request",
			payloadEventStruct: github.CheckRunEvent{Action: new("created")},
		},
		{
			name:               "bad/issue comment not coming from pull request",
			eventType:          "issue_comment",
			triggerTarget:      "pull_request",
			githubClient:       true,
			payloadEventStruct: github.IssueCommentEvent{Action: new("created"), Issue: &github.Issue{}, Repo: sampleRepo},
			wantErrString:      "issue comment is not coming from a pull_request",
		},
		{
			name:          "bad/rerequest error fetching PR",
			githubClient:  true,
			eventType:     "check_run",
			triggerTarget: "pull_request",
			wantErrString: "404",
			payloadEventStruct: github.CheckRunEvent{
				Action: new("rerequested"),
				Repo:   sampleRepo,
				CheckRun: &github.CheckRun{
					CheckSuite: &github.CheckSuite{
						PullRequests: []*github.PullRequest{&samplePR},
					},
				},
			},
			shaRet: "samplePRsha",
		},
		{
			name:               "bad/pull request",
			eventType:          "pull_request",
			triggerTarget:      triggertype.PullRequest.String(),
			payloadEventStruct: samplePRNoRepo,
			wantErrString:      "error parsing payload the repository should not be nil",
		},
		{
			name:               "bad/push",
			eventType:          "push",
			triggerTarget:      triggertype.Push.String(),
			payloadEventStruct: github.PushEvent{},
			wantErrString:      "error parsing payload the repository should not be nil",
		},
		{
			name:          "branch/deleted",
			eventType:     "push",
			triggerTarget: triggertype.Push.String(),
			payloadEventStruct: github.PushEvent{
				Repo: &github.PushEventRepository{
					Owner: &github.User{Login: new("foo")},
					Name:  new("pushRepo"),
				},
				Ref:   new("test"),
				After: new("0000000000000000000000000000000000000000"),
			},
			wantErrString: "branch test has been deleted, exiting",
		},
		{
			// specific run from a check_suite
			name:          "good/rerequest check_run on pull request",
			eventType:     "check_run",
			githubClient:  true,
			triggerTarget: string(triggertype.PullRequest),
			payloadEventStruct: github.CheckRunEvent{
				Action: new("rerequested"),
				Repo:   sampleRepo,
				Sender: rerunSender,
				CheckRun: &github.CheckRun{
					CheckSuite: &github.CheckSuite{
						PullRequests: []*github.PullRequest{&samplePR},
					},
				},
			},
			muxReplies:     map[string]any{"/repos/owner/reponame/pulls/54321": samplePR},
			shaRet:         "samplePRsha",
			wantedSender:   "maintainer",
			wantedUserType: "User",
		},
		// all checks in a check_suite
		{
			name:          "good/rerequest check_suite on pull request",
			eventType:     "check_suite",
			githubClient:  true,
			triggerTarget: string(triggertype.PullRequest),
			payloadEventStruct: github.CheckSuiteEvent{
				Action: new("rerequested"),
				Repo:   sampleRepo,
				Sender: rerunSender,
				CheckSuite: &github.CheckSuite{
					PullRequests: []*github.PullRequest{&samplePR},
				},
			},
			muxReplies:     map[string]any{"/repos/owner/reponame/pulls/54321": samplePR},
			shaRet:         "samplePRsha",
			wantedSender:   "maintainer",
			wantedUserType: "User",
		},
		{
			name:         "good/rerequest on push",
			eventType:    "check_run",
			githubClient: true,
			payloadEventStruct: github.CheckRunEvent{
				Action: new("rerequested"),
				Repo:   sampleRepo,
				Sender: rerunSender,
				CheckRun: &github.CheckRun{
					CheckSuite: &github.CheckSuite{
						HeadBranch: new("main"),
						HeadSHA:    new("headSHACheckSuite"),
					},
				},
			},
			shaRet:         "headSHACheckSuite",
			wantedSender:   "maintainer",
			wantedUserType: "User",
		},
		{
			name:          "good/rerequest check_run null head_branch resolves PR from SHA",
			eventType:     "check_run",
			githubClient:  true,
			triggerTarget: string(triggertype.PullRequest),
			payloadEventStruct: github.CheckRunEvent{
				Action: new("rerequested"),
				Repo:   sampleRepo,
				Sender: rerunSender,
				CheckRun: &github.CheckRun{
					CheckSuite: &github.CheckSuite{
						HeadSHA: new("samplePRsha"),
					},
				},
			},
			muxReplies: map[string]any{
				"/repos/owner/reponame/commits/samplePRsha/pulls": []*github.PullRequest{&samplePR},
			},
			shaRet:                  "samplePRsha",
			wantedPullRequestNumber: 54321,
			wantedSender:            "maintainer",
			wantedUserType:          "User",
		},
		{
			name:          "good/rerequest check_run resolves PR from check_run pull requests",
			eventType:     "check_run",
			githubClient:  true,
			triggerTarget: string(triggertype.PullRequest),
			payloadEventStruct: github.CheckRunEvent{
				Action: new("rerequested"),
				Repo:   sampleRepo,
				Sender: rerunSender,
				CheckRun: &github.CheckRun{
					PullRequests: []*github.PullRequest{&samplePR},
					CheckSuite: &github.CheckSuite{
						HeadSHA: new("samplePRsha"),
					},
				},
			},
			muxReplies: map[string]any{
				"/repos/owner/reponame/pulls/54321": samplePR,
			},
			shaRet:                  "samplePRsha",
			wantedPullRequestNumber: 54321,
			wantedSender:            "maintainer",
			wantedUserType:          "User",
		},
		{
			name:          "bad/rerequest check_run with multiple pull requests in payload",
			eventType:     "check_run",
			githubClient:  true,
			wantErrString: "cannot determine pull request for check_run rerequest: found 2 associated pull requests in webhook payload",
			payloadEventStruct: github.CheckRunEvent{
				Action: new("rerequested"),
				Repo:   sampleRepo,
				CheckRun: &github.CheckRun{
					PullRequests: []*github.PullRequest{
						&samplePR,
						&samplePRAnother,
					},
					CheckSuite: &github.CheckSuite{
						HeadSHA: new("samplePRsha"),
					},
				},
			},
			shaRet: "samplePRsha",
		},
		{
			name:          "bad/rerequest check_run with multiple check suite pull requests in payload",
			eventType:     "check_run",
			githubClient:  true,
			wantErrString: "cannot determine pull request for check_run rerequest: found 2 associated pull requests in webhook payload",
			payloadEventStruct: github.CheckRunEvent{
				Action: new("rerequested"),
				Repo:   sampleRepo,
				CheckRun: &github.CheckRun{
					CheckSuite: &github.CheckSuite{
						PullRequests: []*github.PullRequest{
							&samplePR,
							&samplePRAnother,
						},
						HeadSHA: new("samplePRsha"),
					},
				},
			},
			shaRet: "samplePRsha",
		},
		{
			name:          "bad/rerequest check_suite with multiple pull requests in payload",
			eventType:     "check_suite",
			githubClient:  true,
			wantErrString: "cannot determine pull request for check_suite rerequest: found 2 associated pull requests in webhook payload",
			payloadEventStruct: github.CheckSuiteEvent{
				Action: new("rerequested"),
				Repo:   sampleRepo,
				CheckSuite: &github.CheckSuite{
					PullRequests: []*github.PullRequest{
						&samplePR,
						&samplePRAnother,
					},
					HeadSHA: new("samplePRsha"),
				},
			},
			shaRet: "samplePRsha",
		},
		{
			name:          "good/rerequest check_run null head_branch resolves fork PR from open PR list",
			eventType:     "check_run",
			githubClient:  true,
			triggerTarget: string(triggertype.PullRequest),
			payloadEventStruct: github.CheckRunEvent{
				Action: new("rerequested"),
				Repo:   sampleRepo,
				Sender: rerunSender,
				CheckRun: &github.CheckRun{
					CheckSuite: &github.CheckSuite{
						HeadSHA: new("forkPRsha"),
					},
				},
			},
			muxReplies: map[string]any{
				"/repos/owner/reponame/commits/forkPRsha/pulls": []*github.PullRequest{},
				"/repos/owner/reponame/pulls": []*github.PullRequest{
					{
						Number:  new(987),
						State:   new("open"),
						HTMLURL: new("https://github.com/owner/reponame/pull/987"),
						Head: &github.PullRequestBranch{
							SHA: new("forkPRsha"),
							Ref: new("fork-feature"),
							Repo: &github.Repository{
								Owner: &github.User{
									Login: new("fork-owner"),
								},
								Name:    new("reponame"),
								HTMLURL: new("https://github.com/fork-owner/reponame"),
							},
						},
						Base: &github.PullRequestBranch{
							Ref:  new("main"),
							SHA:  new("basesha"),
							Repo: sampleRepo,
						},
						User: &github.User{
							Login: new("fork-contributor"),
						},
						Title: new("fork PR"),
					},
				},
			},
			shaRet:                  "forkPRsha",
			wantedPullRequestNumber: 987,
			wantedHeadBranch:        "fork-feature",
			wantedHeadURL:           "https://github.com/fork-owner/reponame",
			wantedSender:            "maintainer",
			wantedUserType:          "User",
		},
		{
			name:          "good/rerequest check_run ignores commit API PR when SHA is not PR head",
			eventType:     "check_run",
			githubClient:  true,
			triggerTarget: string(triggertype.PullRequest),
			payloadEventStruct: github.CheckRunEvent{
				Action: new("rerequested"),
				Repo:   sampleRepo,
				Sender: rerunSender,
				CheckRun: &github.CheckRun{
					CheckSuite: &github.CheckSuite{
						HeadSHA: new("forkPRsha"),
					},
				},
			},
			muxReplies: map[string]any{
				"/repos/owner/reponame/commits/forkPRsha/pulls": []*github.PullRequest{
					{
						Number: new(654),
						State:  new("open"),
						Head: &github.PullRequestBranch{
							SHA: new("newerSHA"),
						},
					},
				},
				"/repos/owner/reponame/pulls": []*github.PullRequest{
					{
						Number:  new(987),
						State:   new("open"),
						HTMLURL: new("https://github.com/owner/reponame/pull/987"),
						Head: &github.PullRequestBranch{
							SHA: new("forkPRsha"),
							Ref: new("fork-feature"),
							Repo: &github.Repository{
								Owner: &github.User{
									Login: new("fork-owner"),
								},
								Name:    new("reponame"),
								HTMLURL: new("https://github.com/fork-owner/reponame"),
							},
						},
						Base: &github.PullRequestBranch{
							Ref:  new("main"),
							SHA:  new("basesha"),
							Repo: sampleRepo,
						},
						User: &github.User{
							Login: new("fork-contributor"),
						},
						Title: new("fork PR"),
					},
				},
			},
			shaRet:                  "forkPRsha",
			wantedPullRequestNumber: 987,
			wantedHeadBranch:        "fork-feature",
			wantedHeadURL:           "https://github.com/fork-owner/reponame",
			wantedSender:            "maintainer",
			wantedUserType:          "User",
		},
		{
			name:          "bad/rerequest check_run null head_branch ambiguous fallback PRs found",
			eventType:     "check_run",
			githubClient:  true,
			wantErrString: "found 2 open pull requests associated with the commit",
			payloadEventStruct: github.CheckRunEvent{
				Action: new("rerequested"),
				Repo:   sampleRepo,
				CheckRun: &github.CheckRun{
					CheckSuite: &github.CheckSuite{
						HeadSHA: new("ambiguousFallbackSHA"),
					},
				},
			},
			muxReplies: map[string]any{
				"/repos/owner/reponame/commits/ambiguousFallbackSHA/pulls": []*github.PullRequest{},
				"/repos/owner/reponame/pulls": []*github.PullRequest{
					{
						Number: new(301),
						State:  new("open"),
						Head: &github.PullRequestBranch{
							SHA: new("ambiguousFallbackSHA"),
						},
					},
					{
						Number: new(302),
						State:  new("open"),
						Head: &github.PullRequestBranch{
							SHA: new("ambiguousFallbackSHA"),
						},
					},
				},
			},
		},
		{
			name:          "good/rerequest check_suite null head_branch resolves PR from SHA",
			eventType:     "check_suite",
			githubClient:  true,
			triggerTarget: string(triggertype.PullRequest),
			payloadEventStruct: github.CheckSuiteEvent{
				Action: new("rerequested"),
				Repo:   sampleRepo,
				Sender: rerunSender,
				CheckSuite: &github.CheckSuite{
					HeadSHA: new("samplePRsha"),
				},
			},
			muxReplies: map[string]any{
				"/repos/owner/reponame/commits/samplePRsha/pulls": []*github.PullRequest{&samplePR},
			},
			shaRet:                  "samplePRsha",
			wantedPullRequestNumber: 54321,
			wantedSender:            "maintainer",
			wantedUserType:          "User",
		},
		{
			name:          "bad/rerequest check_run null head_branch no PR found",
			eventType:     "check_run",
			githubClient:  true,
			wantErrString: "cannot determine branch for check_run rerequest",
			payloadEventStruct: github.CheckRunEvent{
				Action: new("rerequested"),
				Repo:   sampleRepo,
				CheckRun: &github.CheckRun{
					CheckSuite: &github.CheckSuite{
						HeadSHA: new("orphanSHA"),
					},
				},
			},
			muxReplies: map[string]any{
				"/repos/owner/reponame/commits/orphanSHA/pulls": []*github.PullRequest{},
				"/repos/owner/reponame/pulls":                   []*github.PullRequest{},
			},
		},
		{
			name:          "bad/rerequest check_suite null head_branch no PR found",
			eventType:     "check_suite",
			githubClient:  true,
			wantErrString: "cannot determine branch for check_suite rerequest",
			payloadEventStruct: github.CheckSuiteEvent{
				Action: new("rerequested"),
				Repo:   sampleRepo,
				CheckSuite: &github.CheckSuite{
					HeadSHA: new("orphanSHA"),
				},
			},
			muxReplies: map[string]any{
				"/repos/owner/reponame/commits/orphanSHA/pulls": []*github.PullRequest{},
				"/repos/owner/reponame/pulls":                   []*github.PullRequest{},
			},
		},
		{
			name:          "bad/rerequest check_run null head_branch only closed PRs found",
			eventType:     "check_run",
			githubClient:  true,
			wantErrString: "cannot determine branch for check_run rerequest",
			payloadEventStruct: github.CheckRunEvent{
				Action: new("rerequested"),
				Repo:   sampleRepo,
				CheckRun: &github.CheckRun{
					CheckSuite: &github.CheckSuite{
						HeadSHA: new("closedOnlySHA"),
					},
				},
			},
			muxReplies: map[string]any{
				"/repos/owner/reponame/commits/closedOnlySHA/pulls": []*github.PullRequest{
					{
						Number: new(111),
						State:  new("closed"),
					},
				},
				"/repos/owner/reponame/pulls": []*github.PullRequest{},
			},
		},
		{
			name:          "bad/rerequest check_suite null head_branch multiple open PRs found",
			eventType:     "check_suite",
			githubClient:  true,
			wantErrString: "found 2 open pull requests associated with the commit",
			payloadEventStruct: github.CheckSuiteEvent{
				Action: new("rerequested"),
				Repo:   sampleRepo,
				CheckSuite: &github.CheckSuite{
					HeadSHA: new("ambiguousSHA"),
				},
			},
			muxReplies: map[string]any{
				"/repos/owner/reponame/commits/ambiguousSHA/pulls": []*github.PullRequest{
					{
						Number: new(101),
						State:  new("open"),
						Head: &github.PullRequestBranch{
							SHA: new("ambiguousSHA"),
						},
					},
					{
						Number: new(202),
						State:  new("open"),
						Head: &github.PullRequestBranch{
							SHA: new("ambiguousSHA"),
						},
					},
				},
			},
		},
		{
			name:          "good/issue comment",
			eventType:     "issue_comment",
			triggerTarget: "pull_request",
			githubClient:  true,
			payloadEventStruct: github.IssueCommentEvent{
				Action: new("created"),
				Issue: &github.Issue{
					PullRequestLinks: &github.PullRequestLinks{
						HTMLURL: new("/666"),
					},
					Number: new(666),
				},
				Repo: sampleRepo,
			},
			muxReplies:     map[string]any{"/repos/owner/reponame/pulls/666": samplePR},
			shaRet:         "samplePRsha",
			wantRequestSet: true,
		},
		{
			name:          "bad/issue comment ok-to-test short sha mismatch",
			eventType:     "issue_comment",
			triggerTarget: triggertype.PullRequest.String(),
			githubClient:  true,
			payloadEventStruct: github.IssueCommentEvent{
				Action: new("created"),
				Issue: &github.Issue{
					PullRequestLinks: &github.PullRequestLinks{
						HTMLURL: new("/666"),
					},
					Number: new(666),
				},
				Repo: sampleRepo,
				Comment: &github.IssueComment{
					Body: new("/ok-to-test deadbee"),
				},
			},
			muxReplies: map[string]any{
				"/repos/owner/reponame/pulls/666":                 samplePR,
				"/repos/owner/reponame/issues/666/comments":       &github.IssueComment{},
				"/repos/owner/reponame/commits/samplePRsha/pulls": []*github.PullRequest{&samplePR},
			},
			requireOkToTestSHA: true,
			wantErrString:      "is not a prefix of the pull request's HEAD SHA",
		},
		{
			name:          "bad/issue comment ok-to-test full sha mismatch",
			eventType:     "issue_comment",
			triggerTarget: triggertype.PullRequest.String(),
			githubClient:  true,
			payloadEventStruct: github.IssueCommentEvent{
				Action: new("created"),
				Issue: &github.Issue{
					PullRequestLinks: &github.PullRequestLinks{
						HTMLURL: new("/666"),
					},
					Number: new(666),
				},
				Repo: sampleRepo,
				Comment: &github.IssueComment{
					Body: new("/ok-to-test 0123456789abcdef0123456789abcdef01234567"),
				},
			},
			muxReplies: map[string]any{
				"/repos/owner/reponame/pulls/666":                 samplePR,
				"/repos/owner/reponame/issues/666/comments":       &github.IssueComment{},
				"/repos/owner/reponame/commits/samplePRsha/pulls": []*github.PullRequest{&samplePR},
			},
			requireOkToTestSHA: true,
			wantErrString:      "does not match the pull request's HEAD SHA",
		},
		{
			name:               "good/pull request",
			eventType:          "pull_request",
			triggerTarget:      triggertype.PullRequest.String(),
			payloadEventStruct: samplePRevent,
			shaRet:             "sampleHeadsha",
			wantedSender:       "user",
		},
		{
			name:               "good/pull request synchronize uses actor as sender",
			eventType:          "pull_request",
			triggerTarget:      triggertype.PullRequest.String(),
			payloadEventStruct: samplePRSyncEvent,
			shaRet:             "sampleHeadsha",
			wantedSender:       "maintainer",
			wantedUserType:     "User",
		},
		{
			name:               "good/pull request synchronize falls back to author without sender",
			eventType:          "pull_request",
			triggerTarget:      triggertype.PullRequest.String(),
			payloadEventStruct: samplePRSyncWithoutSender,
			shaRet:             "sampleHeadsha",
			wantedSender:       "user",
			wantedUserType:     "Bot",
		},
		{
			name:               "good/pull request labeled keeps author as sender",
			eventType:          "pull_request",
			triggerTarget:      triggertype.PullRequest.String(),
			payloadEventStruct: samplePRLabeledEvent,
			shaRet:             "sampleHeadsha",
			wantedSender:       "user",
			wantedUserType:     "Bot",
		},
		{
			name:               "good/pull request closed",
			eventType:          "pull_request",
			triggerTarget:      triggertype.PullRequestClosed.String(),
			payloadEventStruct: samplePrEventClosed,
			shaRet:             "sampleHeadsha",
		},
		{
			name:          "good/push",
			eventType:     "push",
			triggerTarget: "push",
			payloadEventStruct: github.PushEvent{
				Repo: &github.PushEventRepository{
					Owner: &github.User{Login: new("owner")},
					Name:  new("pushRepo"),
				},
				HeadCommit: &github.HeadCommit{ID: new("SHAPush")},
			},
			shaRet: "SHAPush",
		},
		{
			name:          "good/issue comment for retest",
			eventType:     "issue_comment",
			triggerTarget: triggertype.PullRequest.String(),
			githubClient:  true,
			payloadEventStruct: github.IssueCommentEvent{
				Action: new("created"),
				Issue: &github.Issue{
					PullRequestLinks: &github.PullRequestLinks{
						HTMLURL: new("/777"),
					},
					Number: new(777),
				},
				Repo: sampleRepo,
				Comment: &github.IssueComment{
					Body: new("/retest dummy"),
				},
			},
			muxReplies:        map[string]any{"/repos/owner/reponame/pulls/777": samplePR},
			shaRet:            "samplePRsha",
			targetPipelinerun: "dummy",
		},
		{
			name:          "good/issue comment for retest with prefix",
			eventType:     "issue_comment",
			triggerTarget: triggertype.PullRequest.String(),
			githubClient:  true,
			payloadEventStruct: github.IssueCommentEvent{
				Action: new("created"),
				Issue: &github.Issue{
					PullRequestLinks: &github.PullRequestLinks{
						HTMLURL: new("/777"),
					},
					Number: new(777),
				},
				Repo: sampleRepo,
				Comment: &github.IssueComment{
					Body: new("/pac retest dummy"),
				},
			},
			muxReplies:          map[string]any{"/repos/owner/reponame/pulls/777": samplePR},
			shaRet:              "samplePRsha",
			targetPipelinerun:   "dummy",
			gitopscommentprefix: "pac",
		},
		{
			name:          "good/issue comment for test with prefix",
			eventType:     "issue_comment",
			triggerTarget: triggertype.PullRequest.String(),
			githubClient:  true,
			payloadEventStruct: github.IssueCommentEvent{
				Action: new("created"),
				Issue: &github.Issue{
					PullRequestLinks: &github.PullRequestLinks{
						HTMLURL: new("/777"),
					},
					Number: new(777),
				},
				Repo: sampleRepo,
				Comment: &github.IssueComment{
					Body: new("/pac test dummy"),
				},
			},
			muxReplies:          map[string]any{"/repos/owner/reponame/pulls/777": samplePR},
			shaRet:              "samplePRsha",
			targetPipelinerun:   "dummy",
			gitopscommentprefix: "pac",
		},
		{
			name:          "good/issue comment for cancel with prefix",
			eventType:     "issue_comment",
			triggerTarget: triggertype.PullRequest.String(),
			githubClient:  true,
			payloadEventStruct: github.IssueCommentEvent{
				Action: new("created"),
				Issue: &github.Issue{
					PullRequestLinks: &github.PullRequestLinks{
						HTMLURL: new("/777"),
					},
					Number: new(777),
				},
				Repo: sampleRepo,
				Comment: &github.IssueComment{
					Body: new("/pac cancel dummy"),
				},
			},
			muxReplies:              map[string]any{"/repos/owner/reponame/pulls/777": samplePR},
			shaRet:                  "samplePRsha",
			targetCancelPipelinerun: "dummy",
			gitopscommentprefix:     "pac",
		},
		{
			name:          "good/issue comment for cancel all",
			eventType:     "issue_comment",
			triggerTarget: triggertype.PullRequest.String(),
			githubClient:  true,
			payloadEventStruct: github.IssueCommentEvent{
				Action: new("created"),
				Issue: &github.Issue{
					PullRequestLinks: &github.PullRequestLinks{
						HTMLURL: new("/999"),
					},
					Number: new(999),
				},
				Repo: sampleRepo,
				Comment: &github.IssueComment{
					Body: new("/cancel"),
				},
			},
			muxReplies: map[string]any{"/repos/owner/reponame/pulls/999": samplePR},
			shaRet:     "samplePRsha",
		},
		{
			name:          "good/issue comment for cancel a pr",
			eventType:     "issue_comment",
			triggerTarget: triggertype.PullRequest.String(),
			githubClient:  true,
			payloadEventStruct: github.IssueCommentEvent{
				Action: new("created"),
				Issue: &github.Issue{
					PullRequestLinks: &github.PullRequestLinks{
						HTMLURL: new("/888"),
					},
					Number: new(888),
				},
				Repo: sampleRepo,
				Comment: &github.IssueComment{
					Body: new("/cancel dummy"),
				},
			},
			muxReplies:              map[string]any{"/repos/owner/reponame/pulls/888": samplePR},
			shaRet:                  "samplePRsha",
			targetCancelPipelinerun: "dummy",
		},
		{
			name:               "bad/commit comment retest only with github apps",
			wantErrString:      "no github client has been initialized",
			eventType:          "commit_comment",
			triggerTarget:      "push",
			payloadEventStruct: github.CommitCommentEvent{Action: new("created"), Repo: sampleRepo},
		},
		{
			name:               "bad/commit comment for event has no repository reference",
			wantErrString:      "error parsing payload the repository should not be nil",
			eventType:          "commit_comment",
			triggerTarget:      "push",
			githubClient:       true,
			payloadEventStruct: github.CommitCommentEvent{},
		},
		{
			name:          "bad/commit comment for /test command does not contain branch keyword",
			wantErrString: "the GitOps comment `/test dummy rbanch:test` does not contain a branch or tag word",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("samplePRsha"),
					HTMLURL:  new("/777"),
					Body:     new("/test dummy rbanch:test"), // rbanch is wrong word for branch 🙂
				},
			},
			muxReplies:        map[string]any{"/repos/owner/reponame/pulls/777": samplePR},
			shaRet:            "samplePRsha",
			targetPipelinerun: "dummy",
			wantedBranchName:  "main",
		},
		{
			name:          "good/commit comment for retest a pr",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("samplePRsha"),
					HTMLURL:  new("/777"),
					Body:     new("/retest dummy"),
				},
			},
			muxReplies:        map[string]any{"/repos/owner/reponame/pulls/777": samplePR},
			shaRet:            "samplePRsha",
			targetPipelinerun: "dummy",
			wantedBranchName:  "main",
		},
		{
			name:          "good/commit comment for retest a pr with prefix",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("samplePRsha"),
					HTMLURL:  new("/777"),
					Body:     new("/pac retest dummy"),
				},
			},
			muxReplies:          map[string]any{"/repos/owner/reponame/pulls/777": samplePR},
			shaRet:              "samplePRsha",
			targetPipelinerun:   "dummy",
			wantedBranchName:    "main",
			gitopscommentprefix: "pac",
		},
		{
			name:          "good/commit comment for test a pr with prefix",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("samplePRsha"),
					HTMLURL:  new("/777"),
					Body:     new("/pac test dummy"),
				},
			},
			muxReplies:          map[string]any{"/repos/owner/reponame/pulls/777": samplePR},
			shaRet:              "samplePRsha",
			targetPipelinerun:   "dummy",
			wantedBranchName:    "main",
			gitopscommentprefix: "pac",
		},
		{
			name:          "good/commit comment for cancel a pr with prefix",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("samplePRsha"),
					HTMLURL:  new("/777"),
					Body:     new("/pac cancel dummy"),
				},
			},
			muxReplies:                 map[string]any{"/repos/owner/reponame/pulls/777": samplePR},
			shaRet:                     "samplePRsha",
			targetCancelPipelinerun:    "dummy",
			isCancelPipelineRunEnabled: true,
			wantedBranchName:           "main",
			gitopscommentprefix:        "pac",
		},
		{
			name:          "bad/no repository cr matched",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("samplePRsha"),
					HTMLURL:  new("/777"),
					Body:     new("/pac test dummy"),
				},
			},
			muxReplies:          map[string]any{"/repos/owner/reponame/pulls/777": samplePR},
			shaRet:              "samplePRsha",
			gitopscommentprefix: "pac",
			wantRepoCRError:     true,
			wantErrString:       "no repository found matching URL: https://github.com/owner/repo",
		},
		{
			name:          "good/commit comment for retest all",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("samplePRsha"),
					HTMLURL:  new("/777"),
					Body:     new("/retest"),
				},
			},
			muxReplies:       map[string]any{"/repos/owner/reponame/pulls/777": samplePR},
			shaRet:           "samplePRsha",
			wantedBranchName: "main",
		},
		{
			name:          "good/commit comment for test with tag",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("samplePRsha"),
					HTMLURL:  new("/777"),
					Body:     new("/test tag:v1.0.0"),
				},
			},
			shaRet:           "samplePRsha",
			objectType:       "tag",
			wantedBranchName: "refs/tags/v1.0.0",
		},
		{
			name:          "good/commit comment for test with pipelinerun name and tag",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("samplePRsha"),
					HTMLURL:  new("/777"),
					Body:     new("/test dummy tag:v1.0.0"),
				},
			},
			shaRet:            "samplePRsha",
			targetPipelinerun: "dummy",
			objectType:        "tag",
			wantedBranchName:  "refs/tags/v1.0.0",
		},
		{
			name:          "good/commit comment for test tag with object type commit",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("samplePRsha"),
					HTMLURL:  new("/777"),
					Body:     new("/test dummy tag:v1.0.0"),
				},
			},
			shaRet:            "samplePRsha",
			targetPipelinerun: "dummy",
			objectType:        "commit",
			wantedBranchName:  "refs/tags/v1.0.0",
		},
		{
			name:          "bad/commit comment for test tag invalid object type",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("samplePRsha"),
					HTMLURL:  new("/777"),
					Body:     new("/test dummy tag:v1.0.0"),
				},
			},
			shaRet:            "samplePRsha",
			targetPipelinerun: "dummy",
			wantedBranchName:  "refs/tags/v1.0.0",
			objectType:        "blob",
			wantErrString:     "invalid object type for tag v1.0.0: blob",
		},
		{
			name:          "bad/commit comment for test with pipelinerun name and wrong tag keyword",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("samplePRsha"),
					HTMLURL:  new("/777"),
					Body:     new("/test dummy taig:v1.0.0"),
				},
			},
			shaRet:            "samplePRsha",
			targetPipelinerun: "dummy",
			wantedBranchName:  "refs/tags/v1.0.0",
			wantErrString:     "the GitOps comment `/test dummy taig:v1.0.0` does not contain a branch or tag word",
		},
		{
			name:          "good/commit comment for cancel all",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("samplePRsha"),
					HTMLURL:  new("/999"),
					Body:     new("/cancel"),
				},
			},
			muxReplies:                 map[string]any{"/repos/owner/reponame/pulls/999": samplePR},
			shaRet:                     "samplePRsha",
			wantedBranchName:           "main",
			isCancelPipelineRunEnabled: true,
		},
		{
			name:          "good/commit comment for cancel a pr",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("samplePRsha"),
					HTMLURL:  new("/888"),
					Body:     new("/cancel dummy"),
				},
			},
			muxReplies:                 map[string]any{"/repos/owner/reponame/pulls/888": samplePR},
			shaRet:                     "samplePRsha",
			targetCancelPipelinerun:    "dummy",
			wantedBranchName:           "main",
			isCancelPipelineRunEnabled: true,
		},
		{
			name:          "good/commit comment for retest with branch name",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("samplePRsha"),
					HTMLURL:  new("/777"),
					Body:     new("/retest dummy branch:test1"),
				},
			},
			muxReplies: map[string]any{
				"/repos/owner/reponame/pulls/7771": samplePR,
				"/repos/owner/reponame/compare/test1...samplePRsha": &github.CommitsComparison{
					Status: new("behind"),
				},
			},
			shaRet:                     "samplePRsha",
			targetPipelinerun:          "dummy",
			wantedBranchName:           "test1",
			isCancelPipelineRunEnabled: false,
		},
		{
			name:          "good/commit comment for cancel all with branch name",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("samplePRsha"),
					HTMLURL:  new("/999"),
					Body:     new("/cancel branch:test1"),
				},
			},
			muxReplies: map[string]any{
				"/repos/owner/reponame/pulls/9991": samplePR,
				"/repos/owner/reponame/compare/test1...samplePRsha": &github.CommitsComparison{
					Status: new("behind"),
				},
			},
			shaRet:                     "samplePRsha",
			wantedBranchName:           "test1",
			isCancelPipelineRunEnabled: true,
		},
		{
			name:          "good/commit comment for cancel a pr with branch name",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("samplePRsha"),
					HTMLURL:  new("/888"),
					Body:     new("/cancel dummy branch:test1"),
				},
			},
			muxReplies: map[string]any{
				"/repos/owner/reponame/pulls/8881": samplePR,
				"/repos/owner/reponame/compare/test1...samplePRsha": &github.CommitsComparison{
					Status: new("behind"),
				},
			},
			shaRet:                     "samplePRsha",
			targetCancelPipelinerun:    "dummy",
			wantedBranchName:           "test1",
			isCancelPipelineRunEnabled: true,
		},
		{
			name:          "good/commit comment want pull request number",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("samplePRsha"),
					HTMLURL:  new("/888"),
					Body:     new("/retest dummy"),
				},
			},
			muxReplies: map[string]any{
				"/repos/owner/reponame/pulls/8881":                samplePR,
				"/repos/owner/reponame/commits/samplePRsha/pulls": []*github.PullRequest{&samplePR},
			},
			shaRet:                  "samplePRsha",
			targetPipelinerun:       "dummy",
			wantedBranchName:        "main",
			wantedPullRequestNumber: 54321,
		},
		{
			name:          "commit comment to retest a pr with a merge commit",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("samplePRsha"),
					HTMLURL:  new("/777"),
					Body:     new("/retest dummy"),
				},
			},
			muxReplies:        map[string]any{"/repos/owner/reponame/pulls/777": samplePR},
			shaRet:            "samplePRsha",
			targetPipelinerun: "dummy",
			wantedBranchName:  "main",
			isMergeCommit:     true,
		},
		{
			name:          "good/commit comment with branch name where commit is part of branch",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("oldCommitSHA"),
					HTMLURL:  new("/777"),
					Body:     new("/retest dummy branch:develop"),
				},
			},
			muxReplies: map[string]any{
				"/repos/owner/reponame/pulls/777": samplePR,
				"/repos/owner/reponame/compare/develop...oldCommitSHA": &github.CommitsComparison{
					Status: new("behind"),
				},
			},
			shaRet:            "oldCommitSHA",
			targetPipelinerun: "dummy",
			wantedBranchName:  "develop",
		},
		{
			name:          "good/commit comment with branch name where commit is identical to branch head",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("samplePRsha"),
					HTMLURL:  new("/777"),
					Body:     new("/retest dummy branch:develop"),
				},
			},
			muxReplies: map[string]any{
				"/repos/owner/reponame/pulls/777": samplePR,
				"/repos/owner/reponame/compare/develop...samplePRsha": &github.CommitsComparison{
					Status: new("identical"),
				},
			},
			shaRet:            "samplePRsha",
			targetPipelinerun: "dummy",
			wantedBranchName:  "develop",
		},
		{
			name:          "bad/commit comment with branch name where commit is ahead of branch",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("newCommitSHA"),
					HTMLURL:  new("/777"),
					Body:     new("/retest dummy branch:develop"),
				},
			},
			muxReplies: map[string]any{
				"/repos/owner/reponame/compare/develop...newCommitSHA": &github.CommitsComparison{
					Status: new("ahead"),
				},
			},
			shaRet:            "newCommitSHA",
			targetPipelinerun: "dummy",
			wantedBranchName:  "develop",
			wantErrString:     "provided SHA newCommitSHA is not part of the branch develop",
		},
		{
			name:          "bad/commit comment with invalid branch name",
			eventType:     "commit_comment",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.CommitCommentEvent{
				Repo: sampleRepo,
				Comment: &github.RepositoryComment{
					CommitID: new("samplePRsha"),
					HTMLURL:  new("/777"),
					Body:     new("/retest dummy branch:nonexistent-branch"),
				},
			},
			shaRet:            "samplePRsha",
			targetPipelinerun: "dummy",
			wantedBranchName:  "nonexistent-branch",
			wantErrString:     "error comparing refs nonexistent-branch and samplePRsha",
		},
		{
			name:          "good/skip push event for skip-pr-commits setting",
			eventType:     "push",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.PushEvent{
				Ref: new("refs/heads/main"),
				Repo: &github.PushEventRepository{
					Owner: &github.User{Login: new("owner")},
					Name:  new("pushRepo"),
				},
				HeadCommit: &github.HeadCommit{ID: new("SHAPush")},
			},
			shaRet:                    "",
			skipPushEventForPRCommits: true,
			muxReplies:                map[string]any{"/repos/owner/pushRepo/commits/SHAPush/pulls": sampleGhPRs},
			wantErrString:             "",
		},
		{
			name:          "good/skip tag push event for skip-pr-commits setting",
			eventType:     "push",
			triggerTarget: "push",
			githubClient:  true,
			payloadEventStruct: github.PushEvent{
				Ref: new("refs/tags/v1.0.0"),
				Repo: &github.PushEventRepository{
					Owner: &github.User{Login: new("owner")},
					Name:  new("pushRepo"),
				},
				HeadCommit: &github.HeadCommit{ID: new("SHAPush")},
			},
			shaRet:                    "SHAPush",
			skipPushEventForPRCommits: true,
			muxReplies:                map[string]any{"/repos/owner/pushRepo/commits/SHAPush/pulls": sampleGhPRs},
		},
		{
			name:          "good/issue comment without ghClient initializes webhook client",
			eventType:     "issue_comment",
			triggerTarget: "pull_request",
			githubClient:  false,
			payloadEventStruct: github.IssueCommentEvent{
				Action: new("created"),
				Issue: &github.Issue{
					PullRequestLinks: &github.PullRequestLinks{
						HTMLURL: new("/666"),
					},
					Number: new(666),
				},
				Repo: sampleRepo,
			},
			wantErrString: "cannot initialize GitHub webhook client",
		},
		{
			name:          "bad/issue comment no matching repo",
			eventType:     "issue_comment",
			triggerTarget: "pull_request",
			githubClient:  true,
			payloadEventStruct: github.IssueCommentEvent{
				Action: new("created"),
				Issue: &github.Issue{
					PullRequestLinks: &github.PullRequestLinks{
						HTMLURL: new("/666"),
					},
					Number: new(666),
				},
				Repo: sampleRepo,
			},
			wantRepoCRError: true,
			wantErrString:   "no repository found matching URL",
		},
		{
			name:          "bad/release event ghClient initialization failure",
			eventType:     "release",
			triggerTarget: triggertype.Release.String(),
			githubClient:  false,
			payloadEventStruct: github.ReleaseEvent{
				Action: new("released"),
				Repo:   sampleRepo,
				Sender: &github.User{Login: new("releaser"), Type: new("User")},
				Release: &github.RepositoryRelease{
					TagName: "v1.0.0",
				},
			},
			wantErrString: "cannot initialize GitHub webhook client",
		},
		{
			name:          "bad/release event no matching repo",
			eventType:     "release",
			triggerTarget: triggertype.Release.String(),
			githubClient:  true,
			payloadEventStruct: github.ReleaseEvent{
				Action: new("released"),
				Repo:   sampleRepo,
				Sender: &github.User{Login: new("releaser"), Type: new("User")},
				Release: &github.RepositoryRelease{
					TagName: "v1.0.0",
				},
			},
			wantRepoCRError: true,
			wantErrString:   "no repository found matching URL",
		},
		{
			name:          "bad/release event nil repo",
			eventType:     "release",
			triggerTarget: "pull_request",
			githubClient:  true,
			payloadEventStruct: github.ReleaseEvent{
				Action: new("released"),
			},
			wantErrString: "error parsing payload the repository should not be nil",
		},
		{
			name:          "good/release event with annotated tag",
			eventType:     "release",
			triggerTarget: triggertype.Release.String(),
			githubClient:  true,
			payloadEventStruct: github.ReleaseEvent{
				Action: new("released"),
				Repo:   sampleRepo,
				Sender: &github.User{Login: new("releaser"), Type: new("User")},
				Release: &github.RepositoryRelease{
					TagName: "v1.0.0",
					Body:    new(releaseBody),
				},
			},
			muxReplies: map[string]any{
				"/repos/owner/reponame/git/ref/tags/v1.0.0": &github.Reference{
					Object: &github.GitObject{
						SHA:  new("tagObjectSHA"),
						Type: new("tag"),
					},
				},
				"/repos/owner/reponame/git/tags/tagObjectSHA": &github.Tag{
					Object: &github.GitObject{
						SHA: new("releaseCommitSHA"),
					},
				},
			},
			shaRet:            "releaseCommitSHA",
			objectType:        "tag",
			wantedSender:      "releaser",
			wantedUserType:    "User",
			wantedHeadBranch:  "refs/tags/v1.0.0",
			wantedHeadURL:     "https://github.com/owner/repo",
			wantedReleaseBody: releaseBody,
		},
		{
			name:          "good/release event with lightweight tag",
			eventType:     "release",
			triggerTarget: triggertype.Release.String(),
			githubClient:  true,
			payloadEventStruct: github.ReleaseEvent{
				Action: new("released"),
				Repo:   sampleRepo,
				Sender: &github.User{Login: new("releaser"), Type: new("User")},
				Release: &github.RepositoryRelease{
					TagName: "v2.0.0",
				},
			},
			muxReplies: map[string]any{
				"/repos/owner/reponame/git/ref/tags/v2.0.0": &github.Reference{
					Object: &github.GitObject{
						SHA:  new("lightweightCommitSHA"),
						Type: new("commit"),
					},
				},
			},
			shaRet:           "lightweightCommitSHA",
			objectType:       "commit",
			wantedSender:     "releaser",
			wantedUserType:   "User",
			wantedHeadBranch: "refs/tags/v2.0.0",
			wantedHeadURL:    "https://github.com/owner/repo",
		},
		{
			name:          "bad/release event with invalid tag object type",
			eventType:     "release",
			triggerTarget: triggertype.Release.String(),
			githubClient:  true,
			payloadEventStruct: github.ReleaseEvent{
				Action: new("released"),
				Repo:   sampleRepo,
				Sender: &github.User{Login: new("releaser"), Type: new("User")},
				Release: &github.RepositoryRelease{
					TagName: "v3.0.0",
				},
			},
			muxReplies: map[string]any{
				"/repos/owner/reponame/git/ref/tags/v3.0.0": &github.Reference{
					Object: &github.GitObject{
						SHA:  new("blobSHA"),
						Type: new("blob"),
					},
				},
			},
			wantErrString: "invalid object type for tag v3.0.0: blob",
		},
		{
			name:          "bad/release event error getting ref",
			eventType:     "release",
			triggerTarget: triggertype.Release.String(),
			githubClient:  true,
			payloadEventStruct: github.ReleaseEvent{
				Action: new("released"),
				Repo:   sampleRepo,
				Sender: &github.User{Login: new("releaser"), Type: new("User")},
				Release: &github.RepositoryRelease{
					TagName: "v404.0.0",
				},
			},
			wantErrString: "error getting ref for tag v404.0.0",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _ := rtesting.SetupFakeContext(t)
			ghClient, mux, _, teardown := ghtesthelper.SetupGH()
			defer teardown()
			if !tt.githubClient {
				ghClient = nil
			}

			tdata := testclient.Data{}
			repo := v1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Name: "reponame",
				},
				Spec: v1alpha1.RepositorySpec{
					URL: "https://github.com/owner/repo",
				},
			}
			if !tt.wantRepoCRError {
				tdata.Repositories = []*v1alpha1.Repository{&repo}
			}

			if len(tdata.Repositories) > 0 && tt.gitopscommentprefix != "" {
				tdata.Repositories[0].Spec.Settings = &v1alpha1.Settings{
					GitOpsCommandPrefix: tt.gitopscommentprefix,
				}
			}

			stdata, _ := testclient.SeedTestData(t, ctx, tdata)
			logger, _ := logger.GetLogger()
			run := &params.Run{
				Clients: clients.Clients{
					PipelineAsCode: stdata.PipelineAsCode,
					Log:            logger,
					Kube:           stdata.Kube,
				},
				Info: info.Info{
					Controller: &info.ControllerInfo{
						Secret:           "pipelines-as-code-secret",
						GlobalRepository: "global-repo",
					},
					Kube: &info.KubeOpts{
						Namespace: "default",
					},
				},
			}

			for key, value := range tt.muxReplies {
				mux.HandleFunc(key, func(rw http.ResponseWriter, _ *http.Request) {
					bjeez, _ := json.Marshal(value)
					fmt.Fprint(rw, string(bjeez))
				})
			}
			if tt.eventType == "commit_comment" {
				mux.HandleFunc(fmt.Sprintf("/repos/%s/%s/branches/test1",
					"owner", "reponame"), func(rw http.ResponseWriter, _ *http.Request) {
					_, err := fmt.Fprintf(rw, `{
			"name": "test1",
			"commit": {
				"sha": "samplePRsha"
			}
		}`)
					assert.NilError(t, err)
				})
				mux.HandleFunc(fmt.Sprintf("/repos/%s/%s/branches/testnew",
					"owner", "reponame"), func(rw http.ResponseWriter, _ *http.Request) {
					_, err := fmt.Fprintf(rw, `{
			"name": "testnew",
			"commit": {
				"sha": "samplePRshanew"
			}
		}`)
					assert.NilError(t, err)
				})
				mux.HandleFunc(fmt.Sprintf("/repos/%s/%s/branches/main", "owner", "reponame"), func(rw http.ResponseWriter, _ *http.Request) {
					_, err := fmt.Fprintf(rw, `{
			"name": "main",
			"commit": {
				"sha": "samplePRsha"
			}
		}`)
					assert.NilError(t, err)
				})

				mux.HandleFunc(fmt.Sprintf("/repos/%s/%s/git/ref/tags/v1.0.0", "owner", "reponame"), func(rw http.ResponseWriter, _ *http.Request) {
					ref := &github.Reference{
						Object: &github.GitObject{
							SHA:  new("samplePRsha"),
							Type: new(tt.objectType),
						},
					}
					bjeez, _ := json.Marshal(ref)
					fmt.Fprint(rw, string(bjeez))
				})
				mux.HandleFunc(fmt.Sprintf("/repos/%s/%s/git/tags/samplePRsha", "owner", "reponame"), func(rw http.ResponseWriter, _ *http.Request) {
					tag := &github.Tag{
						Object: &github.GitObject{
							SHA: new("samplePRsha"),
						},
					}
					bjeez, _ := json.Marshal(tag)
					fmt.Fprint(rw, string(bjeez))
				})

				mux.HandleFunc(fmt.Sprintf("/repos/%s/%s/git/commits/%s", "owner", "reponame", tt.shaRet), func(rw http.ResponseWriter, _ *http.Request) {
					name := "test"
					email := "test@test.com"
					if tt.isMergeCommit {
						name = "web-flow"
						email = "noreply@github.com"
					}
					commit := &github.Commit{
						SHA: new(tt.shaRet),
						Committer: &github.CommitAuthor{
							Email: new(email),
							Name:  new(name),
						},
					}
					bjeez, _ := json.Marshal(commit)
					fmt.Fprint(rw, string(bjeez))
				})
			}

			gprovider := Provider{
				ghClient: ghClient,
				Logger:   logger,
				pacInfo: &info.PacOpts{
					Settings: settings.Settings{
						RequireOkToTestSHA:        tt.requireOkToTestSHA,
						SkipPushEventForPRCommits: tt.skipPushEventForPRCommits,
					},
				},
			}
			request := &http.Request{Header: map[string][]string{}}
			request.Header.Set("X-GitHub-Event", tt.eventType)

			bjeez, _ := json.Marshal(tt.payloadEventStruct)
			jeez := string(bjeez)
			if tt.jeez != "" {
				jeez = tt.jeez
			}
			ret, err := gprovider.ParsePayload(ctx, run, request, jeez)
			if tt.wantErrString != "" {
				assert.ErrorContains(t, err, tt.wantErrString)
				return
			}
			assert.NilError(t, err)
			// If shaRet is empty, this is a skip case (push event for PR commit)
			// In this case, ret should be nil
			if tt.shaRet == "" {
				assert.Assert(t, ret == nil, "Expected nil result for skipped push event")
				return
			}
			assert.Assert(t, ret != nil)
			assert.Equal(t, tt.shaRet, ret.SHA)
			if tt.eventType == triggertype.PullRequest.String() {
				assert.Equal(t, "my first PR", ret.PullRequestTitle)
			}
			if tt.eventType == "commit_comment" {
				assert.Equal(t, tt.wantedBranchName, ret.HeadBranch)
				assert.Equal(t, tt.wantedBranchName, ret.BaseBranch)
				assert.Equal(t, tt.isCancelPipelineRunEnabled, ret.CancelPipelineRuns)
			}
			if tt.wantedHeadBranch != "" {
				assert.Equal(t, tt.wantedHeadBranch, ret.HeadBranch)
			}
			if tt.wantedHeadURL != "" {
				assert.Equal(t, tt.wantedHeadURL, ret.HeadURL)
			}
			if tt.wantedSender != "" {
				assert.Equal(t, tt.wantedSender, ret.Sender)
			}
			if tt.wantedUserType != "" {
				assert.Equal(t, tt.wantedUserType, gprovider.userType)
			}
			if tt.wantedPullRequestNumber != 0 {
				assert.Equal(t, tt.wantedPullRequestNumber, ret.PullRequestNumber)
			}
			if tt.targetPipelinerun != "" {
				assert.Equal(t, tt.targetPipelinerun, ret.TargetTestPipelineRun)
			}
			if tt.targetCancelPipelinerun != "" {
				assert.Equal(t, tt.targetCancelPipelinerun, ret.TargetCancelPipelineRun)
			}
			if tt.wantRequestSet {
				assert.Assert(t, ret.Request != nil, "Request should be set on returned event")
				assert.Equal(t, ret.Request.Header.Get("X-GitHub-Event"), tt.eventType)
				assert.Assert(t, len(ret.Request.Payload) > 0, "Payload should be set on returned event")
			}
			if tt.wantedReleaseBody != "" {
				assert.Equal(t, tt.wantedReleaseBody, ret.ReleaseBody)
			}
			assert.Equal(t, tt.triggerTarget, string(ret.TriggerTarget))
		})
	}
}

func TestAppTokenEndpointURLs(t *testing.T) {
	tests := []struct {
		name       string
		host       string
		wantAPI    string
		wantUpload string
	}{
		{name: "public", host: "github.com", wantAPI: "https://api.github.com", wantUpload: "https://uploads.github.com/"},
		{name: "server", host: "ghe.example.com", wantAPI: "https://ghe.example.com/api/v3", wantUpload: "https://ghe.example.com/api/uploads/"},
		{name: "cloud repository host", host: "enterprise.ghe.com", wantAPI: "https://api.enterprise.ghe.com", wantUpload: "https://uploads.enterprise.ghe.com/"},
		{name: "cloud API host", host: "api.enterprise.ghe.com", wantAPI: "https://api.enterprise.ghe.com", wantUpload: "https://uploads.enterprise.ghe.com/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PAC_GIT_PROVIDER_TOKEN_APIURL", "")
			ctx := info.StoreNS(t.Context(), "pipelines-as-code")
			run := newTestRun(t, tt.host)
			run.Info.Controller.Secret = "app-secret"
			_, err := run.Clients.Kube.CoreV1().Secrets("pipelines-as-code").Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "app-secret"},
				Data: map[string][]byte{
					"github-application-id": []byte("12345"),
					"github-private-key":    []byte(fakePrivateKey),
				},
			}, metav1.CreateOptions{})
			assert.NilError(t, err)
			originalTransport := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = originalTransport })
			calls := 0
			http.DefaultTransport = roundTripperFunc(func(request *http.Request) (*http.Response, error) {
				calls++
				assert.Equal(t, request.Method, http.MethodPost)
				assert.Equal(t, request.URL.String(), tt.wantAPI+"/app/installations/123/access_tokens")
				assert.Assert(t, strings.HasPrefix(request.Header.Get("Authorization"), "Bearer "))
				return &http.Response{
					StatusCode: http.StatusCreated,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"token":"installation-token","expires_at":"2099-01-01T00:00:00Z"}`)),
				}, nil
			})
			provider := &Provider{Run: run}
			token, err := provider.GetAppToken(ctx, run.Clients.Kube, tt.host, 123, "pipelines-as-code")
			assert.NilError(t, err)
			assert.Equal(t, token, "installation-token")
			assert.Equal(t, calls, 1)
			assert.Equal(t, provider.Client().BaseURL(), tt.wantAPI+"/")
			assert.Equal(t, provider.Client().UploadURL(), tt.wantUpload)
		})
	}
}

func TestAppTokenGeneration(t *testing.T) {
	testNamespace := "pipelinesascode"

	ctxNoSecret, _ := rtesting.SetupFakeContext(t)
	noSecret, _ := testclient.SeedTestData(t, ctxNoSecret, testclient.Data{})
	secretName := "pipelines-as-code-secret"
	configMapName := "pipelines-as-code"

	ctx, _ := rtesting.SetupFakeContext(t)
	webhookSecret := "webhook-secret"
	vaildSecret, _ := testclient.SeedTestData(t, ctx, testclient.Data{
		ConfigMap: emptyAllowlistConfigMap(),
		Secret: []*corev1.Secret{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:      secretName,
					Namespace: testNamespace,
				},
				Data: map[string][]byte{
					"github-application-id": []byte("12345"),
					"github-private-key":    []byte(fakePrivateKey),
					"webhook.secret":        []byte(webhookSecret),
				},
			},
		},
	})

	ctxInvalidAppID, _ := rtesting.SetupFakeContext(t)
	invalidAppID, _ := testclient.SeedTestData(t, ctxInvalidAppID, testclient.Data{
		ConfigMap: emptyAllowlistConfigMap(),
		Secret: []*corev1.Secret{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pipelines-as-code-secret",
					Namespace: testNamespace,
				},
				Data: map[string][]byte{
					"github-application-id": []byte("abcd"),
					"github-private-key":    []byte(fakePrivateKey),
					"webhook.secret":        []byte(webhookSecret),
				},
			},
		},
	})

	ctxInvalidPrivateKey, _ := rtesting.SetupFakeContext(t)
	invalidPrivateKey, _ := testclient.SeedTestData(t, ctxInvalidPrivateKey, testclient.Data{
		ConfigMap: emptyAllowlistConfigMap(),
		Secret: []*corev1.Secret{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pipelines-as-code-secret",
					Namespace: testNamespace,
				},
				Data: map[string][]byte{
					"github-application-id": []byte("12345"),
					"github-private-key":    []byte("invalid-key"),
					"webhook.secret":        []byte(webhookSecret),
				},
			},
		},
	})

	ctxPinnedHost, _ := rtesting.SetupFakeContext(t)
	pinnedHost, _ := testclient.SeedTestData(t, ctxPinnedHost, testclient.Data{
		ConfigMap: []*corev1.ConfigMap{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:      configMapName,
					Namespace: testNamespace,
				},
				Data: map[string]string{
					settings.TrustedProviderHostnamesKey: "other.example.com",
				},
			},
		},
		Secret: []*corev1.Secret{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:      secretName,
					Namespace: testNamespace,
				},
				Data: map[string][]byte{
					"github-application-id": []byte("12345"),
					"github-private-key":    []byte(fakePrivateKey),
					"webhook.secret":        []byte(webhookSecret),
				},
			},
		},
	})
	ctxGHE, _ := rtesting.SetupFakeContext(t)
	gheSecret, _ := testclient.SeedTestData(t, ctxGHE, testclient.Data{
		ConfigMap: []*corev1.ConfigMap{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:      configMapName,
					Namespace: testNamespace,
				},
				Data: map[string]string{},
			},
		},
		Secret: []*corev1.Secret{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:      secretName,
					Namespace: testNamespace,
				},
				Data: map[string][]byte{
					"github-application-id": []byte("12345"),
					"github-private-key":    []byte(fakePrivateKey),
					"webhook.secret":        []byte(webhookSecret),
				},
			},
		},
	})
	ghePayloadEvent := samplePRevent
	ghePayloadEvent.Installation = &github.Installation{ID: &testInstallationID}
	gheRepository := *sampleRepo
	gheRepository.HTMLURL = new("https://github.example.com/owner/repo")
	ghePayloadEvent.Repo = &gheRepository
	ghePayload, err := json.Marshal(ghePayloadEvent)
	assert.NilError(t, err)
	cloudRepository := gheRepository
	cloudRepository.HTMLURL = new("https://enterprise.ghe.com/owner/repo")
	cloudPayloadEvent := ghePayloadEvent
	cloudPayloadEvent.Repo = &cloudRepository
	cloudPayload, err := json.Marshal(cloudPayloadEvent)
	assert.NilError(t, err)

	tests := []struct {
		ctx             context.Context
		ctxNS           string
		name            string
		wantErrSubst    string
		nilClient       bool
		seedData        testclient.Clients
		omitSignature   bool
		enterpriseHost  string
		payload         string
		wantLogMessage  string
		wantLearnedHost string
		wantTokenCalls  int
		wantProviderURL string
		wantGHEURL      string
		wantNilEvent    bool
		eventType       string
	}{
		{
			name:           "secret not found",
			ctx:            ctxNoSecret,
			ctxNS:          "foo",
			seedData:       noSecret,
			wantErrSubst:   `secrets "pipelines-as-code-secret" not found`,
			wantLogMessage: githubAppTokenMintBlockedLog,
		},
		{
			ctx:            ctx,
			name:           "missing webhook signature",
			ctxNS:          testNamespace,
			seedData:       vaildSecret,
			omitSignature:  true,
			wantErrSubst:   "no signature has been detected",
			wantLogMessage: githubAppTokenMintBlockedLog,
		},
		{
			ctx:            ctx,
			name:           "enterprise host does not match signed repository payload",
			ctxNS:          testNamespace,
			seedData:       vaildSecret,
			enterpriseHost: "127.0.0.1:1",
			wantErrSubst:   `GitHub enterprise header host "127.0.0.1:1" does not match signed repository host "github.com"`,
			wantLogMessage: githubAppTokenExfiltrationBlockedLog,
		},
		{
			ctx: ctx,
			// App-level deliveries do not need a provider client and must not use
			// their unsigned enterprise header to select one.
			name:           "installation delivery without repository is skipped",
			ctxNS:          testNamespace,
			seedData:       vaildSecret,
			enterpriseHost: "127.0.0.1:1",
			payload:        fmt.Sprintf(`{"installation":{"id":%d},"repository":{}}`, testInstallationID),
			eventType:      "installation",
			wantNilEvent:   true,
		},
		{
			ctx:          ctx,
			name:         "ping delivery without repository is skipped",
			ctxNS:        testNamespace,
			seedData:     vaildSecret,
			payload:      `{"zen":"Keep it logically awesome.","hook_id":1}`,
			eventType:    "ping",
			wantNilEvent: true,
		},
		{
			ctx:            ctx,
			name:           "repository delivery without repository is refused",
			ctxNS:          testNamespace,
			seedData:       vaildSecret,
			payload:        fmt.Sprintf(`{"installation":{"id":%d},"repository":{}}`, testInstallationID),
			wantErrSubst:   "payload carries no repository",
			wantLogMessage: githubAppTokenExfiltrationBlockedLog,
		},
		{
			ctx:            ctxPinnedHost,
			name:           "signed payload host outside the configured allowlist",
			ctxNS:          testNamespace,
			seedData:       pinnedHost,
			payload:        string(ghePayload),
			wantErrSubst:   "is not listed in",
			wantLogMessage: githubAppTokenExfiltrationBlockedLog,
		},
		{
			ctx:            ctx,
			name:           "secret found",
			ctxNS:          testNamespace,
			seedData:       vaildSecret,
			nilClient:      false,
			wantTokenCalls: 1,
		},
		{
			ctx:             ctxGHE,
			name:            "authenticated enterprise payload configures event endpoints",
			ctxNS:           testNamespace,
			seedData:        gheSecret,
			enterpriseHost:  "github.example.com",
			payload:         string(ghePayload),
			wantLearnedHost: "github.example.com",
			wantTokenCalls:  1,
			wantProviderURL: "https://github.example.com",
			wantGHEURL:      "https://github.example.com",
		},
		{
			ctx:             ctxGHE,
			name:            "cloud payload without enterprise header configures event endpoints",
			ctxNS:           testNamespace,
			seedData:        gheSecret,
			payload:         string(cloudPayload),
			wantTokenCalls:  1,
			wantProviderURL: "https://api.enterprise.ghe.com",
			wantGHEURL:      "https://api.enterprise.ghe.com",
		},
		{
			ctx:            ctxPinnedHost,
			name:           "cloud payload without enterprise header outside allowlist is rejected",
			ctxNS:          testNamespace,
			seedData:       pinnedHost,
			payload:        string(cloudPayload),
			wantErrSubst:   "is not listed in",
			wantLogMessage: githubAppTokenExfiltrationBlockedLog,
		},
		{
			ctx:            ctxGHE,
			name:           "unsigned cloud payload cannot mint tokens",
			ctxNS:          testNamespace,
			seedData:       gheSecret,
			payload:        string(cloudPayload),
			omitSignature:  true,
			wantErrSubst:   "no signature has been detected",
			wantLogMessage: githubAppTokenMintBlockedLog,
		},
		{
			ctx:          ctxInvalidAppID,
			name:         "invalid app id in secret",
			ctxNS:        testNamespace,
			wantErrSubst: `could not parse the github application_id number from secret: strconv.ParseInt: parsing "abcd": invalid syntax`,
			seedData:     invalidAppID,
		},
		{
			ctx:          ctxInvalidPrivateKey,
			name:         "invalid private key in secret",
			ctxNS:        testNamespace,
			wantErrSubst: `could not parse private key: invalid key: Key must be a PEM encoded PKCS1 or PKCS8 key`,
			seedData:     invalidPrivateKey,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeghclient, mux, serverURL, teardown := ghtesthelper.SetupGH()
			defer teardown()
			tokenCalls := 0
			mux.HandleFunc(fmt.Sprintf("/app/installations/%d/access_tokens", testInstallationID), func(w http.ResponseWriter, _ *http.Request) {
				tokenCalls++
				_, _ = fmt.Fprint(w, "{}")
			})
			mux.HandleFunc(fmt.Sprintf("/api/v3/app/installations/%d/access_tokens", testInstallationID), func(w http.ResponseWriter, _ *http.Request) {
				tokenCalls++
				_, _ = fmt.Fprint(w, "{}")
			})

			// adding installation id to event to enforce client creation
			samplePRevent.Installation = &github.Installation{
				ID: &testInstallationID,
			}

			jeez, _ := json.Marshal(samplePRevent)
			if tt.payload != "" {
				jeez = []byte(tt.payload)
			}
			testLogger, observedLogs := logger.GetLogger()
			gprovider := Provider{
				Logger:   testLogger,
				ghClient: fakeghclient,
				pacInfo: &info.PacOpts{
					Settings: settings.Settings{},
				},
			}

			run := &params.Run{
				Clients: clients.Clients{
					Log:  testLogger,
					Kube: tt.seedData.Kube,
				},

				Info: info.Info{
					Controller: &info.ControllerInfo{Secret: secretName, Configmap: configMapName},
				},
			}

			request := &http.Request{Header: map[string][]string{}}
			eventType := tt.eventType
			if eventType == "" {
				eventType = "pull_request"
			}
			request.Header.Set("X-GitHub-Event", eventType)
			if !tt.omitSignature {
				request.Header.Set(github.SHA256SignatureHeader, githubSHA256Signature(webhookSecret, jeez))
			}
			if tt.enterpriseHost != "" {
				request.Header.Set("X-GitHub-Enterprise-Host", tt.enterpriseHost)
			}
			t.Setenv("PAC_GIT_PROVIDER_TOKEN_APIURL", serverURL+"/api/v3")

			tt.ctx = info.StoreCurrentControllerName(tt.ctx, "default")
			tt.ctx = info.StoreNS(tt.ctx, tt.ctxNS)

			event, err := gprovider.ParsePayload(tt.ctx, run, request, string(jeez))
			if tt.wantErrSubst != "" {
				assert.Assert(t, err != nil)
				assert.ErrorContains(t, err, tt.wantErrSubst)
				assert.Equal(t, tokenCalls, tt.wantTokenCalls)
				if tt.wantLogMessage != "" {
					found := false
					for _, entry := range observedLogs.All() {
						if entry.Message == tt.wantLogMessage {
							found = true
							break
						}
					}
					assert.Assert(t, found, "expected log message %q for blocked GitHub App token mint", tt.wantLogMessage)
				}
				return
			}
			assert.NilError(t, err)
			assert.Equal(t, tokenCalls, tt.wantTokenCalls)
			if tt.wantNilEvent {
				assert.Assert(t, event == nil)
				return
			}
			if tt.wantProviderURL != "" {
				assert.Equal(t, tt.wantProviderURL, event.Provider.URL)
				assert.Equal(t, tt.wantGHEURL, event.GHEURL)
			}
			if tt.nilClient {
				assert.Assert(t, gprovider.Client() == nil)
				return
			}

			// Verify client was created successfully for GitHub App
			assert.Assert(t, gprovider.Client() != nil)
			if tt.wantLearnedHost != "" {
				configMap, err := tt.seedData.Kube.CoreV1().ConfigMaps(tt.ctxNS).Get(tt.ctx, configMapName, metav1.GetOptions{})
				assert.NilError(t, err)
				assert.Equal(t, configMap.Data[settings.TrustedProviderHostnamesKey], "")
				assert.Equal(t, configMap.Annotations[keys.AutoTrustedProviderHostnames], tt.wantLearnedHost)
			}
		})
	}
}

func TestGithubEndpointFromPayload(t *testing.T) {
	tests := []struct {
		name           string
		enterpriseHost string
		payload        string
		wantErrSubstr  string
		wantBaseURL    string
		wantAPIURL     string
		wantRepoHost   string
	}{
		{
			name:           "enterprise payload with matching header",
			enterpriseHost: "ghe.example.com",
			payload:        `{"repository":{"html_url":"https://ghe.example.com/owner/repo"}}`,
			wantBaseURL:    "https://ghe.example.com",
			wantAPIURL:     "https://ghe.example.com/api/v3",
			wantRepoHost:   "ghe.example.com",
		},
		{
			name:         "public github payload without enterprise header",
			payload:      `{"repository":{"html_url":"https://github.com/owner/repo"}}`,
			wantAPIURL:   "https://api.github.com",
			wantRepoHost: "github.com",
		},
		{
			name:          "invalid json",
			payload:       `{`,
			wantErrSubstr: "unexpected end of JSON input",
		},
		{
			name:          "missing repository URL",
			payload:       `{"repository":{}}`,
			wantErrSubstr: "payload carries no repository",
		},
		{
			name:          "rejects insecure repository URL",
			payload:       `{"repository":{"html_url":"http://ghe.example.com/owner/repo"}}`,
			wantErrSubstr: "invalid repository URL in GitHub payload",
		},
		{
			name:          "rejects repository URL with userinfo",
			payload:       `{"repository":{"html_url":"https://user@ghe.example.com/owner/repo"}}`,
			wantErrSubstr: "invalid repository URL in GitHub payload",
		},
		{
			name:           "rejects invalid enterprise header",
			enterpriseHost: "http://ghe.example.com",
			payload:        `{"repository":{"html_url":"https://ghe.example.com/owner/repo"}}`,
			wantErrSubstr:  "invalid X-GitHub-Enterprise-Host header",
		},
		{
			name:           "rejects mismatched enterprise header",
			enterpriseHost: "other.example.com",
			payload:        `{"repository":{"html_url":"https://ghe.example.com/owner/repo"}}`,
			wantErrSubstr:  `does not match signed repository host "ghe.example.com"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoint, err := githubEndpointFromPayload(tt.enterpriseHost, tt.payload)
			if tt.wantErrSubstr != "" {
				assert.ErrorContains(t, err, tt.wantErrSubstr)
				return
			}
			assert.NilError(t, err)
			assert.Equal(t, tt.wantBaseURL, endpoint.BaseURL)
			assert.Equal(t, tt.wantAPIURL, endpoint.APIURL)
			assert.Equal(t, tt.wantRepoHost, endpoint.RepositoryHost)
		})
	}
}

func TestParseEventTypeMissingHeader(t *testing.T) {
	provider := &Provider{}
	err := provider.parseEventType(&http.Request{Header: http.Header{}}, info.NewEvent())
	assert.ErrorContains(t, err, "failed to find event type in request header")
}

func TestValidateAppWebhookSignatureRequiresControllerSecret(t *testing.T) {
	const (
		namespace  = "pipelinesascode"
		secretName = "pipelines-as-code-secret"
	)
	ctx, _ := rtesting.SetupFakeContext(t)
	ctx = info.StoreNS(ctx, namespace)
	seedData, _ := testclient.SeedTestData(t, ctx, testclient.Data{
		ConfigMap: emptyAllowlistConfigMap(),
		Secret: []*corev1.Secret{{
			ObjectMeta: metav1.ObjectMeta{
				Name:      secretName,
				Namespace: namespace,
			},
			Data: map[string][]byte{},
		}},
	})
	payload := []byte(`{"repository":{"html_url":"https://github.com/owner/repo"}}`)
	event := info.NewEvent()
	event.Request = &info.Request{
		Header:  http.Header{},
		Payload: payload,
	}
	event.Request.Header.Set(github.SHA256SignatureHeader, githubSHA256Signature("webhook-secret", payload))
	run := &params.Run{
		Clients: clients.Clients{Kube: seedData.Kube},
		Info: info.Info{
			Controller: &info.ControllerInfo{Secret: secretName},
		},
	}

	err := validateAppWebhookSignature(ctx, run, event)
	assert.ErrorContains(t, err, "no webhook secret has been set in controller secret")
}

func TestGetAppTokenRejectsUntrustedHost(t *testing.T) {
	const (
		namespace     = "pipelinesascode"
		secretName    = "pipelines-as-code-secret"
		configMapName = "pipelines-as-code"
	)
	requests := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests++
	}))
	defer server.Close()
	t.Setenv("PAC_GIT_PROVIDER_TOKEN_APIURL", server.URL+"/api/v3")

	ctx, _ := rtesting.SetupFakeContext(t)
	ctx = info.StoreNS(ctx, namespace)
	seedData, _ := testclient.SeedTestData(t, ctx, testclient.Data{
		ConfigMap: []*corev1.ConfigMap{{
			ObjectMeta: metav1.ObjectMeta{
				Name:      configMapName,
				Namespace: namespace,
			},
			Data: map[string]string{
				settings.TrustedProviderHostnamesKey: "github.com",
			},
		}},
	})
	run := &params.Run{
		Clients: clients.Clients{
			Kube: seedData.Kube,
		},
		Info: info.Info{
			Controller: &info.ControllerInfo{Secret: secretName, Configmap: configMapName},
		},
	}
	gprovider := Provider{Run: run}

	// The test server host is not in the allowlist: no JWT must ever reach it.
	_, err := gprovider.GetAppToken(ctx, seedData.Kube, server.URL, 1, namespace)
	assert.ErrorContains(t, err, "is not listed in")
	assert.Equal(t, requests, 0)
}

func TestGetAppTokenRejectsInvalidTokenAPIURL(t *testing.T) {
	const (
		namespace  = "pipelinesascode"
		secretName = "pipelines-as-code-secret"
	)
	t.Setenv("PAC_GIT_PROVIDER_TOKEN_APIURL", "https://example.com/api/v3")

	ctx, _ := rtesting.SetupFakeContext(t)
	ctx = info.StoreNS(ctx, namespace)
	seedData, _ := testclient.SeedTestData(t, ctx, testclient.Data{
		ConfigMap: emptyAllowlistConfigMap(),
		Secret: []*corev1.Secret{{
			ObjectMeta: metav1.ObjectMeta{
				Name:      secretName,
				Namespace: namespace,
			},
			Data: map[string][]byte{
				"github-application-id": []byte("12345"),
				"github-private-key":    []byte(fakePrivateKey),
			},
		}},
	})
	run := &params.Run{
		Clients: clients.Clients{
			Kube: seedData.Kube,
		},
		Info: info.Info{
			Controller: &info.ControllerInfo{Secret: secretName},
		},
	}
	gprovider := Provider{Run: run}

	_, err := gprovider.GetAppToken(ctx, seedData.Kube, "", 1, namespace)
	assert.ErrorContains(t, err, "PAC_GIT_PROVIDER_TOKEN_APIURL must target a loopback IP address")
}

func TestGetAppTokenScopesRepositoryNames(t *testing.T) {
	testNamespace := "pipelinesascode"
	secretName := "pipelines-as-code-secret"

	ctx, _ := rtesting.SetupFakeContext(t)
	seedData, _ := testclient.SeedTestData(t, ctx, testclient.Data{
		ConfigMap: emptyAllowlistConfigMap(),
		Secret: []*corev1.Secret{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:      secretName,
					Namespace: testNamespace,
				},
				Data: map[string][]byte{
					"github-application-id": []byte("12345"),
					"github-private-key":    []byte(fakePrivateKey),
				},
			},
		},
	})

	tests := []struct {
		name            string
		repositoryIDs   []int64
		repositoryNames []string
		wantIDs         []int64
		wantNames       []string
	}{
		{
			name:            "only RepositoryNames",
			repositoryNames: []string{"my-repo"},
			wantNames:       []string{"my-repo"},
		},
		{
			name:          "only RepositoryIDs",
			repositoryIDs: []int64{42},
			wantIDs:       []int64{42},
		},
		{
			name:            "RepositoryIDs takes precedence over RepositoryNames",
			repositoryIDs:   []int64{42},
			repositoryNames: []string{"my-repo"},
			wantIDs:         []int64{42},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, mux, serverURL, teardown := ghtesthelper.SetupGH()
			defer teardown()

			var capturedBody map[string]any
			mux.HandleFunc(fmt.Sprintf("/app/installations/%d/access_tokens", testInstallationID), func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(body, &capturedBody)
				_, _ = fmt.Fprint(w, `{"token":"fake-token","expires_at":"2099-01-01T00:00:00Z"}`)
			})

			logger, _ := logger.GetLogger()
			gprovider := Provider{
				Logger:          logger,
				RepositoryIDs:   tt.repositoryIDs,
				RepositoryNames: tt.repositoryNames,
				Run: &params.Run{
					Clients: clients.Clients{Kube: seedData.Kube},
					Info: info.Info{
						Controller: &info.ControllerInfo{Secret: secretName},
					},
				},
			}

			ctx = info.StoreCurrentControllerName(ctx, "default")
			ctx = info.StoreNS(ctx, testNamespace)

			envRemove := env.PatchAll(t, map[string]string{
				"PAC_GIT_PROVIDER_TOKEN_APIURL": serverURL + "/api/v3",
			})
			defer envRemove()

			token, err := gprovider.GetAppToken(ctx, seedData.Kube, "", testInstallationID, testNamespace)
			assert.NilError(t, err)
			assert.Assert(t, token != "")

			if tt.wantNames != nil {
				raw, ok := capturedBody["repositories"]
				assert.Assert(t, ok, "expected repositories field in token request body")
				rawSlice, ok := raw.([]any)
				assert.Assert(t, ok, "repositories is not an array")
				names := make([]string, 0, len(rawSlice))
				for _, v := range rawSlice {
					s, ok := v.(string)
					assert.Assert(t, ok, "repository name is not a string")
					names = append(names, s)
				}
				assert.DeepEqual(t, tt.wantNames, names)
			} else {
				_, ok := capturedBody["repositories"]
				assert.Assert(t, !ok, "repositories field should not be present when IDs are used")
			}
			if tt.wantIDs != nil {
				raw, ok := capturedBody["repository_ids"]
				assert.Assert(t, ok, "expected repository_ids field in token request body")
				rawSlice, ok := raw.([]any)
				assert.Assert(t, ok, "repository_ids is not an array")
				ids := make([]int64, 0, len(rawSlice))
				for _, v := range rawSlice {
					f, ok := v.(float64)
					assert.Assert(t, ok, "repository_id is not a number")
					ids = append(ids, int64(f))
				}
				assert.DeepEqual(t, tt.wantIDs, ids)
			}
		})
	}
}
