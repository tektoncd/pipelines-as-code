package pipelineascode

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/go-github/v93/github"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/v1alpha1"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/consoleui"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params/clients"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params/info"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params/settings"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params/triggertype"
	ghprovider "github.com/openshift-pipelines/pipelines-as-code/pkg/provider/github"
	testclient "github.com/openshift-pipelines/pipelines-as-code/pkg/test/clients"
	ghtesthelper "github.com/openshift-pipelines/pipelines-as-code/pkg/test/github"
	kitesthelper "github.com/openshift-pipelines/pipelines-as-code/pkg/test/kubernetestint"
	"go.uber.org/zap"
	"gotest.tools/v3/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	rtesting "knative.dev/pkg/reconciler/testing"
)

// placeholderTaskYAML is a Task-only file whose placeholder expands, with the
// PR body, into a PipelineRun document.
const placeholderTaskYAML = `apiVersion: tekton.dev/v1
kind: Task
metadata:
  name: standalone
spec:
  steps:
    - name: a
      image: alpine
      script: echo hi
# {{ body.pull_request.body }}
`

// injectedPipelineRunBody is the PR body that turns the placeholder into a PipelineRun.
const injectedPipelineRunBody = `hello
---
apiVersion: tekton.dev/v1
kind: PipelineRun
metadata:
  name: injected
  annotations:
    pipelinesascode.tekton.dev/on-event: "[pull_request]"
    pipelinesascode.tekton.dev/on-target-branch: "[*]"
spec:
  pipelineSpec:
    tasks:
      - name: t
        taskSpec:
          steps:
            - name: s
              image: alpine
              script: echo injected
`

// signedRequest returns a webhook request whose GitHub signature matches payload.
func signedRequest(t *testing.T, payload []byte, secret string) *info.Request {
	t.Helper()
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	header := make(http.Header)
	header.Set(github.SHA256SignatureHeader, "sha256="+hex.EncodeToString(mac.Sum(nil)))
	return &info.Request{Header: header, Payload: payload}
}

func TestMatchRepoPRPlaceholderPipelineRun(t *testing.T) {
	tests := []struct {
		name        string
		tektonYAML  string
		wantMatched int
		wantErrMsg  string
	}{
		{
			name:        "task only placeholder that would expand into a pipelinerun does not run",
			tektonYAML:  placeholderTaskYAML,
			wantMatched: 0,
		},
		{
			name:       "pipelinerun from an outsider still requires authorization",
			tektonYAML: pipelineRunYAML,
			wantErrMsg: "failed to run create status, user is not allowed to run the CI",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseCtx, _ := rtesting.SetupFakeContext(t)
			ctx := info.StoreNS(baseCtx, "pac")
			logger := zap.NewNop().Sugar()

			ghClient, mux, _, teardown := ghtesthelper.SetupGH()
			defer teardown()

			mux.HandleFunc("/repos/owner/repo/git/commits/123abc", func(rw http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(rw, `{"sha":"123abc","html_url":"https://example.com/commit/123abc","message":"msg"}`)
			})
			mux.HandleFunc("/orgs/owner/members", func(rw http.ResponseWriter, _ *http.Request) { fmt.Fprint(rw, `[]`) })
			mux.HandleFunc("/repos/owner/repo/collaborators/outsider", func(rw http.ResponseWriter, _ *http.Request) {
				rw.WriteHeader(http.StatusNotFound)
			})
			mux.HandleFunc("/repos/owner/repo/statuses/123abc", func(rw http.ResponseWriter, _ *http.Request) { fmt.Fprint(rw, `{}`) })
			// root tree with a .tekton directory, which holds one file
			mux.HandleFunc("/repos/owner/repo/git/trees/123abc", func(rw http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(rw, `{"sha":"123abc","tree":[{"path":".tekton","type":"tree","sha":"tektonsha"}]}`)
			})
			mux.HandleFunc("/repos/owner/repo/git/trees/tektonsha", func(rw http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(rw, `{"sha":"tektonsha","tree":[{"path":"pr.yaml","type":"blob","sha":"blobsha"}]}`)
			})
			// the .tekton files are read through GraphQL, the first one under the alias file0
			mux.HandleFunc("/api/graphql", func(rw http.ResponseWriter, _ *http.Request) {
				resp := map[string]any{"data": map[string]any{"repository": map[string]any{
					"file0": map[string]any{"text": tt.tektonYAML},
				}}}
				_ = json.NewEncoder(rw).Encode(resp)
			})

			pacInfo := &info.PacOpts{Settings: settings.DefaultSettings()}
			vcx := &ghprovider.Provider{Token: new("token"), Logger: logger}
			vcx.SetGithubClient(ghClient)
			vcx.SetPacInfo(pacInfo)

			k8int := &kitesthelper.KinterfaceTest{GetSecretResult: map[string]string{"pipelines-as-code-secret": "secret", "secret": "token", "webhook-secret": "secret"}}
			repositories := []*v1alpha1.Repository{{
				ObjectMeta: metav1.ObjectMeta{Name: "repo", Namespace: "ns"},
				Spec: v1alpha1.RepositorySpec{
					URL: "https://example.com/owner/repo",
					GitProvider: &v1alpha1.GitProvider{
						Secret:        &v1alpha1.Secret{Name: "secret"},
						WebhookSecret: &v1alpha1.Secret{Name: "webhook-secret"},
					},
				},
			}}
			stdata, _ := testclient.SeedTestData(t, ctx, testclient.Data{Repositories: repositories})
			cs := &params.Run{
				Info: info.NewInfo(),
				Clients: clients.Clients{
					PipelineAsCode: stdata.PipelineAsCode,
					Kube:           stdata.Kube,
					Tekton:         stdata.Pipeline,
					Log:            logger,
				},
			}
			cs.Clients.SetConsoleUI(consoleui.FallBackConsole{})

			ev := &info.Event{
				Organization:  "owner",
				Repository:    "repo",
				URL:           "https://example.com/owner/repo",
				SHA:           "123abc",
				SHATitle:      "msg",
				SHAURL:        "https://example.com/commit/123abc",
				BaseBranch:    "main",
				HeadBranch:    "feature",
				EventType:     triggertype.PullRequest.String(),
				TriggerTarget: triggertype.PullRequest,
				Sender:        "outsider",
				// the PR body is what the placeholder expands with
				Event: map[string]any{
					"pull_request": map[string]any{"body": injectedPipelineRunBody},
				},
				Provider: &info.Provider{Token: "token", WebhookSecret: "secret"},
				Request:  signedRequest(t, []byte("{}"), "secret"),
			}

			p := NewPacs(ev, vcx, cs, pacInfo, k8int, logger, nil)
			matched, _, repo, err := p.matchRepoPR(context.Background())
			if tt.wantErrMsg != "" {
				assert.ErrorContains(t, err, tt.wantErrMsg)
				assert.Assert(t, repo == nil)
				return
			}
			assert.NilError(t, err)
			assert.Assert(t, repo != nil)
			assert.Equal(t, tt.wantMatched, len(matched))
		})
	}
}
