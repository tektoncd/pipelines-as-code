package pipelineascode

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/go-github/v93/github"
	apipac "github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/keys"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/v1alpha1"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/consoleui"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/events"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/opscomments"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params/clients"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params/info"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params/settings"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params/triggertype"
	prgroup "github.com/openshift-pipelines/pipelines-as-code/pkg/pipelinerungroup"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/provider"
	ghprovider "github.com/openshift-pipelines/pipelines-as-code/pkg/provider/github"
	testclient "github.com/openshift-pipelines/pipelines-as-code/pkg/test/clients"
	ghtesthelper "github.com/openshift-pipelines/pipelines-as-code/pkg/test/github"
	kitesthelper "github.com/openshift-pipelines/pipelines-as-code/pkg/test/kubernetestint"
	testprovider "github.com/openshift-pipelines/pipelines-as-code/pkg/test/provider"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	"go.uber.org/zap"
	zapobserver "go.uber.org/zap/zaptest/observer"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"knative.dev/pkg/apis"
	knativeduckv1 "knative.dev/pkg/apis/duck/v1"
	rtesting "knative.dev/pkg/reconciler/testing"
)

func TestPacRunCheckNeedUpdate(t *testing.T) {
	tests := []struct {
		name                 string
		tmpl                 string
		upgradeMessageSubstr string
		needupdate           bool
	}{
		{
			name:       "no need",
			tmpl:       ` secretName: "foo-bar-foo"`,
			needupdate: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := NewPacs(nil, nil, &params.Run{Clients: clients.Clients{}}, &info.PacOpts{}, nil, nil, nil)
			got, needupdate := p.checkNeedUpdate(tt.tmpl)
			if tt.upgradeMessageSubstr != "" {
				assert.Assert(t, strings.Contains(got, tt.upgradeMessageSubstr))
			}
			assert.Assert(t, needupdate == tt.needupdate)
		})
	}
}

func TestGetRepositoryRevisionForProvenance(t *testing.T) {
	tests := []struct {
		name       string
		event      *info.Event
		provenance string
		want       string
	}{
		{
			name: "source provenance uses immutable event revision",
			event: &info.Event{
				PipelineRunSourceRevision: "dc922f5ea0c57ef5fb1cbc0f3ea550dfe3b5786e",
			},
			provenance: "source",
			want:       "dc922f5ea0c57ef5fb1cbc0f3ea550dfe3b5786e",
		},
		{
			name: "default branch provenance uses default branch",
			event: &info.Event{
				DefaultBranch:             "main",
				PipelineRunSourceRevision: "dc922f5ea0c57ef5fb1cbc0f3ea550dfe3b5786e",
			},
			provenance: "default_branch",
			want:       "main",
		},
		{
			name: "ordinary event leaves repository revision unset",
			event: &info.Event{
				DefaultBranch: "main",
			},
			provenance: "default_branch",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, getRepositoryRevisionForProvenance(tt.event, tt.provenance))
		})
	}
}

func TestChangePipelineRun(t *testing.T) {
	repo := &v1alpha1.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "testrepo",
			Namespace: "test",
		},
	}

	prs := []*tektonv1.PipelineRun{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "{{git_auth_secret}}",
				Namespace: "{{ repo_name }}",
			},
		},
	}

	jsonErrorPRs := []*tektonv1.PipelineRun{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "json-error-pr",
				Namespace: "test",
			},
			Spec: tektonv1.PipelineRunSpec{
				Params: []tektonv1.Param{
					{
						Name: "my-param",
						Value: tektonv1.ParamValue{
							// We are intentionally leaving this empty:
							// Type: tektonv1.ParamTypeString,
							StringVal: "some-value",
						},
					},
				},
			},
		},
	}

	tests := []struct {
		name           string
		prs            []*tektonv1.PipelineRun
		expectedErrors []string
	}{
		{
			name: "test with params",
			prs:  prs,
		},
		{
			name: "test with json error",
			prs:  jsonErrorPRs,
			expectedErrors: []string{
				"failed to marshal PipelineRun json-error-pr",
				"impossible ParamValues.Type: \"\"",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			event := info.NewEvent()
			event.Repository = "testrepo"
			p := &PacRun{event: event}
			ctx, _ := rtesting.SetupFakeContext(t)
			err := p.changePipelineRun(ctx, repo, tt.prs)
			if len(tt.expectedErrors) != 0 {
				for _, expectedError := range tt.expectedErrors {
					assert.ErrorContains(t, err, expectedError)
				}
				return
			}
			assert.NilError(t, err)
			assert.Assert(t, strings.HasPrefix(tt.prs[0].GetName(), "pac-gitauth"), tt.prs[0].GetName(), "has no pac-gitauth prefix")
			assert.Assert(t, tt.prs[0].GetAnnotations()[apipac.GitAuthSecret] != "")
			assert.Assert(t, tt.prs[0].GetNamespace() == "testrepo", "namespace should be testrepo: %v", tt.prs[0].GetNamespace())
		})
	}
}

func TestFilterRunningPipelineRunOnTargetTest(t *testing.T) {
	testPipeline := "test"
	prs := []*tektonv1.PipelineRun{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "pipelinerun-" + testPipeline,
				Annotations: map[string]string{
					apipac.OriginalPRName: testPipeline,
				},
			},
		},
	}
	ret := filterRunningPipelineRunOnTargetTest("", prs)
	assert.Assert(t, ret == nil)
	ret = filterRunningPipelineRunOnTargetTest(testPipeline, prs)
	assert.Equal(t, prs[0].GetName(), ret.GetName())
	prs = []*tektonv1.PipelineRun{}
	ret = filterRunningPipelineRunOnTargetTest(testPipeline, prs)
	assert.Assert(t, ret == nil)
}

func TestPipelineRunIdentifier(t *testing.T) {
	tests := []struct {
		name string
		pr   *tektonv1.PipelineRun
		want string
	}{
		{
			name: "nil pipelinerun",
			want: "<nil>",
		},
		{
			name: "uses name first",
			pr: &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "named", GenerateName: "generated-"},
			},
			want: "named",
		},
		{
			name: "uses generate name when name is empty",
			pr: &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "generated-"},
			},
			want: "generated-",
		},
		{
			name: "unnamed pipelinerun",
			pr:   &tektonv1.PipelineRun{},
			want: "<unnamed>",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, pipelineRunIdentifier(tt.pr))
		})
	}
}

func TestResolveTargetNamespaceRepo(t *testing.T) {
	tests := []struct {
		name          string
		fallbackRepo  *v1alpha1.Repository
		pr            *tektonv1.PipelineRun
		repositories  []*v1alpha1.Repository
		wantNil       bool
		wantNamespace string
	}{
		{
			name:    "nil fallback returns nil",
			pr:      &tektonv1.PipelineRun{},
			wantNil: true,
		},
		{
			name: "nil pipelinerun returns fallback",
			fallbackRepo: &v1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "foo"},
			},
			wantNamespace: "foo",
		},
		{
			name: "missing target namespace returns fallback",
			fallbackRepo: &v1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "foo"},
			},
			pr:            &tektonv1.PipelineRun{},
			wantNamespace: "foo",
		},
		{
			name: "same target namespace returns fallback",
			fallbackRepo: &v1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "foo"},
			},
			pr: &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{apipac.TargetNamespace: "foo"},
				},
			},
			wantNamespace: "foo",
		},
		{
			name: "missing target namespace repo returns nil",
			fallbackRepo: &v1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "foo"},
				Spec:       v1alpha1.RepositorySpec{URL: "https://example.com/owner/repo"},
			},
			pr: &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{apipac.TargetNamespace: "bar"},
				},
			},
			repositories: []*v1alpha1.Repository{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "foo"},
					Spec:       v1alpha1.RepositorySpec{URL: "https://example.com/owner/repo"},
				},
			},
			wantNil: true,
		},
		{
			name: "matching target namespace repo is returned",
			fallbackRepo: &v1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "foo"},
				Spec:       v1alpha1.RepositorySpec{URL: "https://example.com/owner/repo"},
			},
			pr: &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{apipac.TargetNamespace: "bar"},
				},
			},
			repositories: []*v1alpha1.Repository{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "foo"},
					Spec:       v1alpha1.RepositorySpec{URL: "https://example.com/owner/repo"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "bar", Namespace: "bar"},
					Spec:       v1alpha1.RepositorySpec{URL: "https://example.com/owner/repo"},
				},
			},
			wantNamespace: "bar",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			observerCore, _ := zapobserver.New(zap.InfoLevel)
			logger := zap.New(observerCore).Sugar()
			ctx, _ := rtesting.SetupFakeContext(t)
			stdata, _ := testclient.SeedTestData(t, ctx, testclient.Data{Repositories: tt.repositories})
			run := &params.Run{
				Clients: clients.Clients{
					PipelineAsCode: stdata.PipelineAsCode,
					Log:            logger,
				},
			}
			p := NewPacs(
				&info.Event{URL: "https://example.com/owner/repo"},
				&testprovider.TestProviderImp{},
				run,
				&info.PacOpts{},
				nil,
				logger,
				nil,
			)

			got := p.resolveTargetNamespaceRepo(ctx, tt.fallbackRepo, tt.pr)
			if tt.wantNil {
				assert.Assert(t, got == nil)
				return
			}
			assert.Assert(t, got != nil)
			assert.Equal(t, tt.wantNamespace, got.GetNamespace())
		})
	}
}

type getTektonDirErrorProvider struct {
	testprovider.TestProviderImp
	err error
}

func (p *getTektonDirErrorProvider) GetTektonDir(context.Context, *info.Event, string, string) (string, error) {
	return "", p.err
}

// tektonDirStubProvider returns a fixed .tekton directory and counts the fetches.
type tektonDirStubProvider struct {
	testprovider.TestProviderImp
	templates string
	err       error
	calls     int
}

func (p *tektonDirStubProvider) GetTektonDir(context.Context, *info.Event, string, string) (string, error) {
	p.calls++
	return p.templates, p.err
}

const (
	standaloneTaskYAML = `apiVersion: tekton.dev/v1
kind: Task
metadata:
  name: standalone
spec:
  steps:
    - name: hello
      image: alpine
      script: echo hi
`
	standalonePipelineYAML = `apiVersion: tekton.dev/v1
kind: Pipeline
metadata:
  name: standalone
spec:
  tasks:
    - name: hello
      taskSpec:
        steps:
          - name: hello
            image: alpine
            script: echo hi
`
	pipelineRunYAML = `apiVersion: tekton.dev/v1
kind: PipelineRun
metadata:
  name: pr
spec:
  pipelineSpec:
    tasks:
      - name: hello
        taskSpec:
          steps:
            - name: hello
              image: alpine
              script: echo hi
`
)

func TestHasPipelineRunTemplates(t *testing.T) {
	tests := []struct {
		name      string
		templates string
		err       error
		want      bool
	}{
		{
			name:      "no tekton dir has nothing to run",
			templates: "",
			want:      false,
		},
		{
			name:      "only a standalone task has nothing to run",
			templates: standaloneTaskYAML,
			want:      false,
		},
		{
			name:      "only a standalone pipeline has nothing to run",
			templates: standalonePipelineYAML,
			want:      false,
		},
		{
			name:      "a task next to a pipelinerun can run",
			templates: standaloneTaskYAML + "---\n" + pipelineRunYAML,
			want:      true,
		},
		{
			name:      "a pipelinerun can run",
			templates: pipelineRunYAML,
			want:      true,
		},
		{
			name:      "an undecodable document keeps the usual checks",
			templates: "apiVersion: tekton.dev/v1\nkind: PipelineRun\nspec: [\n",
			want:      true,
		},
		{
			name: "a fetch error keeps the usual checks",
			err:  errors.New("failed to list .tekton dir"),
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := &tektonDirStubProvider{templates: tt.templates, err: tt.err}
			p := &PacRun{event: &info.Event{}, vcx: stub, logger: zap.NewNop().Sugar()}
			assert.Equal(t, tt.want, p.hasPipelineRunTemplates(context.Background(), &v1alpha1.Repository{}))
		})
	}
}

func TestFetchTektonDirOncePerEvent(t *testing.T) {
	tests := []struct {
		name      string
		templates string
		err       error
	}{
		{
			name:      "templates are fetched once",
			templates: pipelineRunYAML,
		},
		{
			name: "empty result is fetched once",
		},
		{
			name: "error is fetched once",
			err:  errors.New("failed to list .tekton dir"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := &tektonDirStubProvider{templates: tt.templates, err: tt.err}
			p := &PacRun{event: &info.Event{}, vcx: stub, logger: zap.NewNop().Sugar()}
			repo := &v1alpha1.Repository{}
			// the access check and the matching both ask for the directory
			p.hasPipelineRunTemplates(context.Background(), repo)
			got, err := p.fetchTektonDir(context.Background(), repo)
			assert.Equal(t, tt.templates, got)
			assert.Equal(t, tt.err, err)
			assert.Equal(t, 1, stub.calls)
		})
	}
}

func TestGetPipelineRunsFromRepoTektonDirBranches(t *testing.T) {
	tests := []struct {
		name          string
		event         *info.Event
		provider      provider.Interface
		wantErr       string
		wantLogSubstr string
		wantMatched   []string
		wantFollowUps []string
		disabled      bool
	}{
		{
			name: "pull request yaml error without parseable filename returns error",
			event: &info.Event{
				EventType:     triggertype.PullRequest.String(),
				TriggerTarget: triggertype.PullRequest,
			},
			provider: &getTektonDirErrorProvider{err: fmt.Errorf("error unmarshalling yaml file")},
			wantErr:  "error unmarshalling yaml file",
		},
		{
			name: "push yaml error is logged and treated as no match",
			event: &info.Event{
				EventType:     triggertype.Push.String(),
				TriggerTarget: triggertype.Push,
			},
			provider:      &getTektonDirErrorProvider{err: fmt.Errorf("error unmarshalling yaml file pr.yaml: yaml: bad")},
			wantLogSubstr: "PipelineRun YAML validation err: error unmarshalling yaml file pr.yaml: yaml: bad",
		},
		{
			name: "ok to test empty tekton dir creates no status and returns no match",
			event: &info.Event{
				EventType:     opscomments.OkToTestCommentEventType.String(),
				TriggerTarget: triggertype.PullRequest,
				URL:           "https://example.com/owner/repo",
			},
			provider:      &testprovider.TestProviderImp{CreateStatusErorring: true},
			wantLogSubstr: "cannot locate templates in .tekton/ directory",
		},
		{
			name: "incoming event with unknown target pipelinerun returns no match",
			event: &info.Event{
				EventType:         "incoming",
				TriggerTarget:     triggertype.Push,
				TargetPipelineRun: "missing",
				HeadBranch:        "main",
				BaseBranch:        "main",
			},
			provider: &testprovider.TestProviderImp{TektonDirTemplate: `apiVersion: tekton.dev/v1beta1
kind: PipelineRun
metadata:
  name: present
  annotations:
    pipelinesascode.tekton.dev/on-target-branch: "[main]"
    pipelinesascode.tekton.dev/on-event: "[incoming]"
spec:
  pipelineSpec:
    tasks:
    - name: task
      taskSpec:
        steps:
        - name: task
          image: quay.io/prometheus/busybox
          script: |
            exit 0
`},
			wantLogSubstr: "cannot find pipelinerun missing for matching an incoming event in this repository",
		},
		{
			name: "incoming event targeting a follow-up is rejected",
			event: &info.Event{
				EventType:         "incoming",
				TriggerTarget:     triggertype.Push,
				TargetPipelineRun: "deploy",
				HeadBranch:        "main",
				BaseBranch:        "main",
			},
			provider: &testprovider.TestProviderImp{TektonDirTemplate: `apiVersion: tekton.dev/v1
kind: PipelineRun
metadata:
  name: build
  annotations:
    pipelinesascode.tekton.dev/on-target-branch: "[main]"
    pipelinesascode.tekton.dev/on-event: "[incoming]"
spec:
  pipelineSpec:
    tasks:
    - name: task
      taskSpec:
        steps:
        - name: task
          image: quay.io/prometheus/busybox
          script: |
            exit 0
---
apiVersion: tekton.dev/v1
kind: PipelineRun
metadata:
  name: deploy
  annotations:
    pipelinesascode.tekton.dev/on-pipelinerun: '["build"]'
    pipelinesascode.tekton.dev/on-cel-expression: runs.build.status == "Succeeded"
spec:
  pipelineSpec:
    tasks:
    - name: task
      taskSpec:
        steps:
        - name: task
          image: quay.io/prometheus/busybox
          script: |
            exit 0
`},
			wantLogSubstr: "cannot run the pipelinerun deploy from an incoming webhook: it is a follow-up",
		},
		{
			name: "incoming event targeting a dependency plans its follow-ups",
			event: &info.Event{
				EventType:         "incoming",
				TriggerTarget:     triggertype.Push,
				TargetPipelineRun: "build",
				HeadBranch:        "main",
				BaseBranch:        "main",
				Request:           &info.Request{},
			},
			provider: &testprovider.TestProviderImp{TektonDirTemplate: `apiVersion: tekton.dev/v1
kind: PipelineRun
metadata:
  name: build
  annotations:
    pipelinesascode.tekton.dev/on-target-branch: "[main]"
    pipelinesascode.tekton.dev/on-event: "[incoming]"
spec:
  pipelineSpec:
    tasks:
    - name: task
      taskSpec:
        steps:
        - name: task
          image: quay.io/prometheus/busybox
          script: |
            exit 0
---
apiVersion: tekton.dev/v1
kind: PipelineRun
metadata:
  name: lint
  annotations:
    pipelinesascode.tekton.dev/on-target-branch: "[main]"
    pipelinesascode.tekton.dev/on-event: "[incoming]"
spec:
  pipelineSpec:
    tasks:
    - name: task
      taskSpec:
        steps:
        - name: task
          image: quay.io/prometheus/busybox
          script: |
            exit 0
---
apiVersion: tekton.dev/v1
kind: PipelineRun
metadata:
  name: deploy
  annotations:
    pipelinesascode.tekton.dev/on-pipelinerun: '["build"]'
    pipelinesascode.tekton.dev/on-cel-expression: runs.build.status == "Succeeded"
spec:
  pipelineSpec:
    tasks:
    - name: task
      taskSpec:
        steps:
        - name: task
          image: quay.io/prometheus/busybox
          script: |
            exit 0
`},
			// only the target starts, its follow-up waits on it
			wantMatched:   []string{"build"},
			wantFollowUps: []string{"deploy"},
		},
		{
			name: "payload variables in a follow-up are ignored while the feature is off",
			event: &info.Event{
				EventType:         "incoming",
				TriggerTarget:     triggertype.Push,
				TargetPipelineRun: "build",
				HeadBranch:        "main",
				BaseBranch:        "main",
				Request:           &info.Request{},
			},
			provider: &testprovider.TestProviderImp{TektonDirTemplate: `apiVersion: tekton.dev/v1
kind: PipelineRun
metadata:
  name: build
  annotations:
    pipelinesascode.tekton.dev/on-target-branch: "[main]"
    pipelinesascode.tekton.dev/on-event: "[incoming]"
spec:
  pipelineSpec:
    tasks:
    - name: task
      taskSpec:
        steps:
        - name: task
          image: quay.io/prometheus/busybox
          script: |
            exit 0
---
apiVersion: tekton.dev/v1
kind: PipelineRun
metadata:
  name: deploy
  annotations:
    pipelinesascode.tekton.dev/on-pipelinerun: '["build"]'
spec:
  params:
    - name: number
      value: "{{ body.number }}"
  pipelineSpec:
    tasks:
    - name: task
      taskSpec:
        steps:
        - name: task
          image: quay.io/prometheus/busybox
          script: |
            exit 0
`},
			disabled:    true,
			wantMatched: []string{"build"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			observerCore, logCatcher := zapobserver.New(zap.InfoLevel)
			logger := zap.New(observerCore).Sugar()
			ctx, _ := rtesting.SetupFakeContext(t)
			stdata, _ := testclient.SeedTestData(t, ctx, testclient.Data{})
			run := &params.Run{
				Clients: clients.Clients{
					Kube:   stdata.Kube,
					Tekton: stdata.Pipeline,
					Log:    logger,
				},
			}
			run.Clients.SetConsoleUI(consoleui.FallBackConsole{})
			repo := &v1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: "repo", Namespace: "namespace"},
				Spec:       v1alpha1.RepositorySpec{URL: "https://example.com/owner/repo"},
			}
			pacOpts := info.NewPacOpts()
			pacOpts.EnableFollowUpRuns = !tt.disabled
			p := NewPacs(tt.event, tt.provider, run, pacOpts, nil, logger, nil)
			p.eventEmitter = events.NewEventEmitter(stdata.Kube, logger)

			matchedPRs, _, err := p.getPipelineRunsFromRepo(ctx, repo)
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			assert.NilError(t, err)
			matchedNames := []string{}
			for _, m := range matchedPRs {
				matchedNames = append(matchedNames, prgroup.DefinitionName(m.PipelineRun))
			}
			assert.DeepEqual(t, append([]string{}, tt.wantMatched...), matchedNames)
			followUpNames := []string{}
			for _, fu := range p.followUps {
				followUpNames = append(followUpNames, fu.Name)
			}
			assert.DeepEqual(t, append([]string{}, tt.wantFollowUps...), followUpNames)
			if tt.wantLogSubstr != "" {
				assert.Assert(t, logCatcher.FilterMessageSnippet(tt.wantLogSubstr).Len() > 0, logCatcher.All())
			}
		})
	}
}

func TestCreateNeutralStatusError(t *testing.T) {
	tests := []struct {
		name    string
		errored bool
		wantErr string
	}{
		{
			name: "status creation succeeds",
		},
		{
			name:    "status creation error is wrapped",
			errored: true,
			wantErr: "failed to run create status",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			observerCore, _ := zapobserver.New(zap.InfoLevel)
			logger := zap.New(observerCore).Sugar()
			p := NewPacs(
				&info.Event{URL: "https://example.com/owner/repo"},
				&testprovider.TestProviderImp{CreateStatusErorring: tt.errored},
				&params.Run{Clients: clients.Clients{}},
				&info.PacOpts{},
				nil,
				logger,
				nil,
			)

			err := p.createNeutralStatus(context.Background(), "title", "text")
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			assert.NilError(t, err)
		})
	}
}

func TestGetPipelineRunsFromRepoExplicitTestUsesTargetNamespaceRepo(t *testing.T) {
	observerCore, _ := zapobserver.New(zap.InfoLevel)
	logger := zap.New(observerCore).Sugar()

	tests := []struct {
		name                string
		targetNamespaceLine string
		wantRepositoryNS    string
		wantRepositoryName  string
		wantNoMatch         bool
	}{
		{
			name:                "uses target namespace repo from annotation",
			targetNamespaceLine: "    pipelinesascode.tekton.dev/target-namespace: \"bar\"",
			wantRepositoryNS:    "bar",
			wantRepositoryName:  "bar",
		},
		{
			name:                "falls back to matched repo when annotation is absent",
			targetNamespaceLine: "",
			wantRepositoryNS:    "foo",
			wantRepositoryName:  "foo",
		},
		{
			name:                "skips pipelinerun when target namespace repo not found",
			targetNamespaceLine: "    pipelinesascode.tekton.dev/target-namespace: \"nonexistent\"",
			wantNoMatch:         true,
		},
	}

	template := `apiVersion: tekton.dev/v1beta1
kind: PipelineRun
metadata:
  name: pr-gitops-comment
  annotations:
    pipelinesascode.tekton.dev/on-target-branch: "[main]"
    pipelinesascode.tekton.dev/on-event: "[pull_request]"
%s
spec:
  pipelineSpec:
    tasks:
    - name: task
      taskSpec:
        steps:
        - name: task
          image: quay.io/prometheus/busybox
          script: |
            echo "HELLOMOTO"
            exit 0
`

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _ := rtesting.SetupFakeContext(t)

			repositories := []*v1alpha1.Repository{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "foo",
						Namespace: "foo",
					},
					Spec: v1alpha1.RepositorySpec{
						URL: "https://ghe.pipelinesascode.com/pipelines-as-code/e2e",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "bar",
						Namespace: "bar",
					},
					Spec: v1alpha1.RepositorySpec{
						URL: "https://ghe.pipelinesascode.com/pipelines-as-code/e2e",
					},
				},
			}
			stdata, _ := testclient.SeedTestData(t, ctx, testclient.Data{
				Repositories: repositories,
			})

			cs := &params.Run{
				Clients: clients.Clients{
					PipelineAsCode: stdata.PipelineAsCode,
					Kube:           stdata.Kube,
					Tekton:         stdata.Pipeline,
					Log:            logger,
				},
				Info: info.Info{},
			}
			cs.Clients.SetConsoleUI(consoleui.FallBackConsole{})

			event := &info.Event{
				URL:           "https://ghe.pipelinesascode.com/pipelines-as-code/e2e",
				Organization:  "pipelines-as-code",
				Repository:    "e2e",
				Sender:        "foo",
				SHA:           "abc123",
				HeadBranch:    "main",
				BaseBranch:    "main",
				EventType:     opscomments.TestSingleCommentEventType.String(),
				TriggerTarget: triggertype.PullRequest,
				State: info.State{
					TargetTestPipelineRun: "pr-gitops-comment",
				},
			}

			p := NewPacs(
				event,
				&testprovider.TestProviderImp{TektonDirTemplate: fmt.Sprintf(template, tt.targetNamespaceLine)},
				cs,
				&info.PacOpts{},
				nil,
				logger,
				nil,
			)

			matchedPRs, _, err := p.getPipelineRunsFromRepo(ctx, repositories[0])
			assert.NilError(t, err)
			if tt.wantNoMatch {
				assert.Equal(t, len(matchedPRs), 0)
				return
			}
			assert.Equal(t, len(matchedPRs), 1)
			assert.Assert(t, matchedPRs[0].Repo != nil)
			assert.Equal(t, matchedPRs[0].Repo.GetNamespace(), tt.wantRepositoryNS)
			assert.Equal(t, matchedPRs[0].Repo.GetName(), tt.wantRepositoryName)
		})
	}
}

// revisionRecordingProvider captures the revision getPipelineRunsFromRepo ends up handing to
// the provider when it resolves a repository-local Task reference.
type revisionRecordingProvider struct {
	*testprovider.TestProviderImp
	fileInsideRepoRevision string
}

func (v *revisionRecordingProvider) GetFileInsideRepo(ctx context.Context, event *info.Event, file, revision string) (string, error) {
	v.fileInsideRepoRevision = revision
	return v.TestProviderImp.GetFileInsideRepo(ctx, event, file, revision)
}

// TestGetPipelineRunsFromRepoRepositoryRevision guards the wiring that carries the revision
// chosen for the event all the way into resolve.Opts, not just the selection helper itself.
func TestGetPipelineRunsFromRepoRepositoryRevision(t *testing.T) {
	const (
		branchCreateSHA = "dc922f5ea0c57ef5fb1cbc0f3ea550dfe3b5786e"
		localTaskPath   = "tasks/repository-local-task.yaml"
	)
	template := `apiVersion: tekton.dev/v1beta1
kind: PipelineRun
metadata:
  name: pr-push
  annotations:
    pipelinesascode.tekton.dev/on-target-branch: "[main]"
    pipelinesascode.tekton.dev/on-event: "[push]"
    pipelinesascode.tekton.dev/task: "` + localTaskPath + `"
spec:
  pipelineSpec:
    tasks:
    - name: repository-local
      taskRef:
        name: repository-local-task
`
	localTask := `apiVersion: tekton.dev/v1beta1
kind: Task
metadata:
  name: repository-local-task
spec:
  steps:
  - name: task
    image: quay.io/prometheus/busybox
    script: |
      exit 0
`

	tests := []struct {
		name         string
		provenance   string
		event        *info.Event
		wantRevision string
	}{
		{
			name: "source provenance pins repository-local tasks to the event revision",
			event: &info.Event{
				PipelineRunSourceRevision: branchCreateSHA,
				DefaultBranch:             "main",
			},
			wantRevision: branchCreateSHA,
		},
		{
			name:       "default_branch provenance pins repository-local tasks to the default branch",
			provenance: "default_branch",
			event: &info.Event{
				PipelineRunSourceRevision: branchCreateSHA,
				DefaultBranch:             "main",
			},
			wantRevision: "main",
		},
		{
			name:  "ordinary event leaves the provider to pick its own revision",
			event: &info.Event{DefaultBranch: "main"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			observerCore, _ := zapobserver.New(zap.InfoLevel)
			logger := zap.New(observerCore).Sugar()
			ctx, _ := rtesting.SetupFakeContext(t)

			repo := &v1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "foo"},
				Spec: v1alpha1.RepositorySpec{
					URL:      "https://ghe.pipelinesascode.com/pipelines-as-code/e2e",
					Settings: &v1alpha1.Settings{PipelineRunProvenance: tt.provenance},
				},
			}
			stdata, _ := testclient.SeedTestData(t, ctx, testclient.Data{
				Repositories: []*v1alpha1.Repository{repo},
			})
			cs := &params.Run{
				Clients: clients.Clients{
					PipelineAsCode: stdata.PipelineAsCode,
					Kube:           stdata.Kube,
					Tekton:         stdata.Pipeline,
					Log:            logger,
				},
			}
			cs.Clients.SetConsoleUI(consoleui.FallBackConsole{})

			event := tt.event
			event.URL = repo.Spec.URL
			event.Organization = "pipelines-as-code"
			event.Repository = "e2e"
			event.Sender = "foo"
			event.SHA = branchCreateSHA
			event.HeadBranch = "main"
			event.BaseBranch = "main"
			event.EventType = "push"
			event.TriggerTarget = triggertype.Push

			vcx := &revisionRecordingProvider{
				TestProviderImp: &testprovider.TestProviderImp{
					TektonDirTemplate: template,
					FilesInsideRepo:   map[string]string{localTaskPath: localTask},
				},
			}
			pacInfo := &info.PacOpts{Settings: settings.Settings{RemoteTasks: true}}
			p := NewPacs(event, vcx, cs, pacInfo, nil, logger, nil)
			p.eventEmitter = events.NewEventEmitter(stdata.Kube, logger)

			matchedPRs, _, err := p.getPipelineRunsFromRepo(ctx, repo)
			assert.NilError(t, err)
			assert.Equal(t, 1, len(matchedPRs))
			assert.Equal(t, tt.wantRevision, vcx.fileInsideRepoRevision)
		})
	}
}

func TestGetPipelineRunsFromRepoFollowUpRemoteTasks(t *testing.T) {
	definitions := func(followUpTask string) string {
		return `apiVersion: tekton.dev/v1
kind: PipelineRun
metadata:
  name: build
  annotations:
    pipelinesascode.tekton.dev/on-target-branch: "[main]"
    pipelinesascode.tekton.dev/on-event: "[push]"
    pipelinesascode.tekton.dev/task: ".tekton/build-task.yaml"
spec:
  pipelineSpec:
    tasks:
    - name: build
      taskRef:
        name: build-task
---
apiVersion: tekton.dev/v1
kind: PipelineRun
metadata:
  name: deploy
  annotations:
    pipelinesascode.tekton.dev/on-pipelinerun: '["build"]'
    pipelinesascode.tekton.dev/on-cel-expression: runs.build.status == "Succeeded"
    pipelinesascode.tekton.dev/task: "` + followUpTask + `"
spec:
  pipelineSpec:
    tasks:
    - name: deploy
      taskRef:
        name: deploy-task
`
	}
	task := func(name string) string {
		return `apiVersion: tekton.dev/v1
kind: Task
metadata:
  name: ` + name + `
spec:
  steps:
  - name: task
    image: quay.io/prometheus/busybox
    script: |
      exit 0
`
	}

	tests := []struct {
		name         string
		followUpTask string
	}{
		{
			name:         "a remote task of a follow-up is not fetched at event time",
			followUpTask: ".tekton/deploy-task.yaml",
		},
		{
			name:         "an unavailable remote task of a follow-up does not fail the event",
			followUpTask: ".tekton/missing-task.yaml",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			observerCore, _ := zapobserver.New(zap.InfoLevel)
			logger := zap.New(observerCore).Sugar()
			ctx, _ := rtesting.SetupFakeContext(t)
			stdata, _ := testclient.SeedTestData(t, ctx, testclient.Data{})
			cs := &params.Run{Clients: clients.Clients{Kube: stdata.Kube, Tekton: stdata.Pipeline, Log: logger}}
			cs.Clients.SetConsoleUI(consoleui.FallBackConsole{})
			repo := &v1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: "repo", Namespace: "namespace"},
				Spec:       v1alpha1.RepositorySpec{URL: "https://example.com/owner/repo"},
			}
			event := &info.Event{
				URL: repo.Spec.URL, Organization: "owner", Repository: "repo",
				SHA: "sha", HeadBranch: "main", BaseBranch: "main",
				EventType: "push", TriggerTarget: triggertype.Push, Request: &info.Request{},
			}
			vcx := &testprovider.TestProviderImp{
				TektonDirTemplate: definitions(tt.followUpTask),
				// deploy-task is deliberately absent: fetching it would fail
				FilesInsideRepo: map[string]string{".tekton/build-task.yaml": task("build-task")},
			}
			p := NewPacs(event, vcx, cs, &info.PacOpts{Settings: settings.Settings{RemoteTasks: true, EnableFollowUpRuns: true}}, nil, logger, nil)
			p.eventEmitter = events.NewEventEmitter(stdata.Kube, logger)

			matchedPRs, _, err := p.getPipelineRunsFromRepo(ctx, repo)
			assert.NilError(t, err)
			assert.Equal(t, 1, len(matchedPRs))
			assert.Equal(t, "build", prgroup.DefinitionName(matchedPRs[0].PipelineRun))
			assert.Equal(t, 1, len(p.followUps))
			assert.Equal(t, "deploy", p.followUps[0].Name)
		})
	}
}

func TestGetPipelineRunsFromRepo(t *testing.T) {
	pullRequestEvent := &info.Event{
		SHA:           "principale",
		Organization:  "organizationes",
		Repository:    "lagaffe",
		URL:           "https://service/documentation",
		HeadBranch:    "main",
		BaseBranch:    "main",
		Sender:        "fantasio",
		EventType:     "pull_request",
		TriggerTarget: "pull_request",
	}
	okToTestEvent := &info.Event{
		SHA:           "principale",
		Organization:  "organizationes",
		Repository:    "lagaffe",
		URL:           "https://service/documentation",
		HeadBranch:    "main",
		BaseBranch:    "main",
		Sender:        "fantasio",
		EventType:     "ok-to-test-comment",
		TriggerTarget: "pull_request",
	}
	retestAllEvent := &info.Event{
		SHA:               "principale",
		Organization:      "organizationes",
		Repository:        "lagaffe",
		URL:               "https://service/documentation",
		HeadBranch:        "main",
		BaseBranch:        "main",
		Sender:            "fantasio",
		EventType:         opscomments.RetestAllCommentEventType.String(),
		TriggerTarget:     "pull_request",
		PullRequestNumber: 10,
	}
	testExplicitNoMatchPREvent := &info.Event{
		SHA:           "principale",
		Organization:  "organizationes",
		Repository:    "lagaffe",
		URL:           "https://service/documentation",
		HeadBranch:    "main",
		BaseBranch:    "main",
		Sender:        "fantasio",
		TriggerTarget: "pull_request",
		State: info.State{
			TargetTestPipelineRun: "no-match",
		},
	}

	noOpsCommentEvent := &info.Event{
		SHA:           "principale",
		Organization:  "organizationes",
		Repository:    "lagaffe",
		URL:           "https://service/documentation",
		HeadBranch:    "main",
		BaseBranch:    "main",
		Sender:        "fantasio",
		EventType:     opscomments.NoOpsCommentEventType.String(),
		TriggerTarget: "pull_request",
	}

	tests := []struct {
		name                           string
		repositories                   *v1alpha1.Repository
		tektondir                      string
		expectedNumberOfPruns          int
		expectedNumberOfUnmatchedPruns int
		event                          *info.Event
		logSnippet                     string
		wantErr                        bool
		seedData                       *testclient.Data
	}{
		{
			name: "more than one pipelinerun in .tekton dir",
			repositories: &v1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "testrepo",
					Namespace: "test",
				},
				Spec: v1alpha1.RepositorySpec{},
			},
			tektondir:                      "testdata/pull_request_multiplepipelineruns",
			expectedNumberOfPruns:          2,
			expectedNumberOfUnmatchedPruns: 1,
			event:                          pullRequestEvent,
		},
		{
			name: "single pipelinerun in .tekton dir",
			repositories: &v1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "testrepo",
					Namespace: "test",
				},
				Spec: v1alpha1.RepositorySpec{},
			},
			tektondir:             "testdata/pull_request",
			expectedNumberOfPruns: 1,
			event:                 pullRequestEvent,
		},
		{
			name: "invalid tekton pipelineruns in directory",
			repositories: &v1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "testrepo",
					Namespace: "test",
				},
				Spec: v1alpha1.RepositorySpec{},
			},
			tektondir:  "testdata/invalid_tekton_yaml",
			event:      pullRequestEvent,
			logSnippet: `json: cannot unmarshal object into Go struct field PipelineSpec.spec.pipelineSpec.tasks of type []v1beta1.PipelineTask`,
		},
		{
			name: "no-match pipelineruns in .tekton dir, only matched should be returned",
			repositories: &v1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "testrepo",
					Namespace: "test",
				},
				Spec: v1alpha1.RepositorySpec{},
			},
			// we have 3 PR in there 2 that has a match on pull request and 1 that is a no-matching
			// matching those two that is matching here
			tektondir:                      "testdata/no-match",
			expectedNumberOfPruns:          2,
			expectedNumberOfUnmatchedPruns: 1,
			event:                          pullRequestEvent,
		},
		{
			name: "no-match pipelineruns in .tekton dir, only match the no-match",
			repositories: &v1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "testrepo",
					Namespace: "test",
				},
				Spec: v1alpha1.RepositorySpec{},
			},
			// we have 3 PR in there 2 that has a match on pull request and 1 that is a no-matching
			// matching that only one here
			tektondir:             "testdata/no-match",
			expectedNumberOfPruns: 1,
			event:                 testExplicitNoMatchPREvent,
		},
		{
			name: "no-match pipelineruns in .tekton dir, on ok-to-test command for an external user",
			repositories: &v1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "testrepo",
					Namespace: "test",
				},
				Spec: v1alpha1.RepositorySpec{},
			},
			// if `testdata/no_yaml` dir is supplied here p.getPipelineRunsFromRepo func will return after
			// GetTektonDir so providing `testdat/push_branch` so that it should call MatchPipelineRunsByAnnotation
			// first and then create a neutral check-run.
			tektondir:                      "testdata/push_branch",
			expectedNumberOfPruns:          0,
			expectedNumberOfUnmatchedPruns: 1,
			event:                          okToTestEvent,
		},
		{
			name: "no .tekton dir in repository",
			repositories: &v1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "testrepo",
					Namespace: "test",
				},
				Spec: v1alpha1.RepositorySpec{},
			},
			tektondir:             "testdata/no_tekton_dir",
			expectedNumberOfPruns: 0,
			event:                 okToTestEvent,
		},
		{
			name: "same name pipelineruns error on regular event",
			repositories: &v1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "testrepo",
					Namespace: "test",
				},
				Spec: v1alpha1.RepositorySpec{},
			},
			tektondir: "testdata/same_name_pipelineruns",
			event:     pullRequestEvent,
			wantErr:   true,
		},
		{
			name: "same name pipelineruns skipped on no-ops comment event",
			repositories: &v1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "testrepo",
					Namespace: "test",
				},
				Spec: v1alpha1.RepositorySpec{},
			},
			tektondir:             "testdata/same_name_pipelineruns",
			expectedNumberOfPruns: 0,
			event:                 noOpsCommentEvent,
			logSnippet:            "skipping MetadataResolve error for no-ops comment event",
		},
		{
			name: "retest when all pipelines already succeeded returns no runs and posts comment",
			repositories: &v1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "testrepo",
					Namespace: "test",
				},
				Spec: v1alpha1.RepositorySpec{},
			},
			tektondir:             "testdata/pull_request",
			expectedNumberOfPruns: 0,
			event:                 retestAllEvent,
			logSnippet:            "All PipelineRuns for this commit have already succeeded",
			seedData: &testclient.Data{
				Repositories: []*v1alpha1.Repository{{
					ObjectMeta: metav1.ObjectMeta{Name: "testrepo", Namespace: "test"},
					Spec:       v1alpha1.RepositorySpec{},
				}},
				PipelineRuns: []*tektonv1.PipelineRun{{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pull_request-xyz",
						Namespace: "test",
						Labels: map[string]string{
							apipac.SHA:            "principale",
							apipac.OriginalPRName: "pull_request",
						},
						Annotations: map[string]string{
							apipac.OriginalPRName: "pull_request",
						},
					},
					Status: tektonv1.PipelineRunStatus{
						Status: knativeduckv1.Status{
							Conditions: knativeduckv1.Conditions{{
								Type:   apis.ConditionSucceeded,
								Status: corev1.ConditionTrue,
							}},
						},
					},
				}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			observerCore, logCatcher := zapobserver.New(zap.InfoLevel)
			logger := zap.New(observerCore).Sugar()
			ctx, _ := rtesting.SetupFakeContext(t)
			fakeclient, mux, _, teardown := ghtesthelper.SetupGH()
			defer teardown()

			// For retest-when-all-succeeded case, CreateComment is called; register handler so it succeeds.
			if tt.name == "retest when all pipelines already succeeded returns no runs and posts comment" {
				mux.HandleFunc("/repos/organizationes/lagaffe/issues/10/comments", func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost {
						w.WriteHeader(http.StatusCreated)
					}
				})
			}
			if tt.tektondir != "" {
				ghtesthelper.SetupGitTree(t, mux, tt.tektondir, tt.event, false)
			}

			seedData := testclient.Data{}
			if tt.seedData != nil {
				seedData = *tt.seedData
			}
			stdata, _ := testclient.SeedTestData(t, ctx, seedData)
			cs := &params.Run{
				Clients: clients.Clients{
					PipelineAsCode: stdata.PipelineAsCode,
					Log:            logger,
					Kube:           stdata.Kube,
					Tekton:         stdata.Pipeline,
				},
			}
			cs.Clients.SetConsoleUI(consoleui.FallBackConsole{})
			k8int := &kitesthelper.KinterfaceTest{
				ConsoleURL: "https://console.url",
			}
			vcx := &ghprovider.Provider{
				Token:  new("None"),
				Logger: logger,
			}
			vcx.SetGithubClient(fakeclient)
			pacInfo := &info.PacOpts{
				Settings: settings.Settings{
					ApplicationName:    "Pipelines as Code CI",
					SecretAutoCreation: true,
					RemoteTasks:        true,
				},
			}
			vcx.SetPacInfo(pacInfo)
			p := NewPacs(tt.event, vcx, cs, pacInfo, k8int, logger, nil)
			p.eventEmitter = events.NewEventEmitter(stdata.Kube, logger)
			matchedPRs, unmatchedPRs, err := p.getPipelineRunsFromRepo(ctx, tt.repositories)
			if tt.wantErr {
				assert.Assert(t, err != nil, "expected an error but got nil")
				return
			}
			assert.NilError(t, err)
			matchedPRNames := make([]string, len(matchedPRs))
			for i := range matchedPRs {
				matchedPRNames[i] = matchedPRs[i].PipelineRun.GetGenerateName()
			}
			if tt.logSnippet != "" {
				assert.Assert(t, logCatcher.FilterMessageSnippet(tt.logSnippet).Len() > 0, logCatcher.All())
			}
			assert.Equal(t, len(matchedPRNames), tt.expectedNumberOfPruns)
			assert.Equal(t, len(unmatchedPRs), tt.expectedNumberOfUnmatchedPruns)
		})
	}
}

func TestVerifyRepoAndUser(t *testing.T) {
	observerCore, _ := zapobserver.New(zap.InfoLevel)
	logger := zap.New(observerCore).Sugar()

	payload := []byte(`{"key": "value"}`)
	mac := hmac.New(sha256.New, []byte("secret"))
	mac.Write(payload)
	sha256secret := hex.EncodeToString(mac.Sum(nil))

	header := make(http.Header)
	header.Set(github.SHA256SignatureHeader, fmt.Sprintf("sha256=%s", sha256secret))

	request := &info.Request{
		Header:  header,
		Payload: payload,
	}

	tests := []struct {
		name          string
		runevent      info.Event
		repositories  []*v1alpha1.Repository
		webhookSecret string
		wantRepoNil   bool
		wantErr       bool
		wantErrMsg    string
		setup         func(t *testing.T, mux *http.ServeMux)
	}{
		{
			name: "no repository match",
			runevent: info.Event{
				Organization:  "owner",
				Repository:    "repo",
				URL:           "https://example.com/owner/repo",
				SHA:           "123abc",
				EventType:     triggertype.PullRequest.String(),
				TriggerTarget: triggertype.PullRequest,
			},
			wantRepoNil: true,
			wantErr:     false,
		},
		{
			name: "missing git_provider section",
			runevent: info.Event{
				Organization:  "owner",
				Repository:    "repo",
				URL:           "https://example.com/owner/repo",
				SHA:           "123abc",
				EventType:     triggertype.PullRequest.String(),
				TriggerTarget: triggertype.PullRequest,
			},
			repositories: []*v1alpha1.Repository{{
				ObjectMeta: metav1.ObjectMeta{Name: "repo", Namespace: "ns"},
				Spec:       v1alpha1.RepositorySpec{URL: "https://example.com/owner/repo"},
			}},
			wantRepoNil: false,
			wantErr:     true,
			wantErrMsg:  "cannot get secret from repository: failed to find git_provider details in repository spec: ns/repo",
		},
		{
			name: "webhook validation failure",
			runevent: info.Event{
				Organization:   "owner",
				Repository:     "repo",
				URL:            "https://example.com/owner/repo",
				SHA:            "123abc",
				EventType:      triggertype.PullRequest.String(),
				TriggerTarget:  triggertype.PullRequest,
				InstallationID: 1,
				Request:        &info.Request{Header: http.Header{}},
			},
			repositories: []*v1alpha1.Repository{{
				ObjectMeta: metav1.ObjectMeta{Name: "repo", Namespace: "ns"},
				Spec:       v1alpha1.RepositorySpec{URL: "https://example.com/owner/repo"},
			}},
			wantRepoNil: false,
			wantErr:     true,
			wantErrMsg:  "could not validate payload, check your webhook secret?: no signature has been detected, for security reason we are not allowing webhooks that has no secret",
		},
		{
			name: "webhook secret is not set",
			runevent: info.Event{
				Organization:   "owner",
				Repository:     "repo",
				URL:            "https://example.com/owner/repo",
				SHA:            "123abc",
				EventType:      triggertype.PullRequest.String(),
				TriggerTarget:  triggertype.PullRequest,
				InstallationID: 1,
				Request:        request,
			},
			repositories: []*v1alpha1.Repository{{
				ObjectMeta: metav1.ObjectMeta{Name: "repo", Namespace: "ns"},
				Spec:       v1alpha1.RepositorySpec{URL: "https://example.com/owner/repo"},
			}},
			wantRepoNil: false,
			wantErr:     true,
			wantErrMsg:  "could not validate payload, check your webhook secret?: no webhook secret has been set, in repository CR or secret",
		},
		{
			name: "permission denied push comment",
			runevent: info.Event{
				Organization:   "owner",
				Repository:     "repo",
				URL:            "https://example.com/owner/repo",
				SHA:            "123abc",
				EventType:      opscomments.TestAllCommentEventType.String(),
				TriggerTarget:  triggertype.Push,
				Sender:         "intruder",
				InstallationID: 1,
				Request:        request,
			},
			repositories: []*v1alpha1.Repository{{
				ObjectMeta: metav1.ObjectMeta{Name: "repo", Namespace: "ns"},
				Spec:       v1alpha1.RepositorySpec{URL: "https://example.com/owner/repo"},
			}},
			webhookSecret: "secret",
			wantRepoNil:   true,
			wantErr:       true,
			wantErrMsg:    "failed to run create status, user is not allowed to run the CI",
		},
		{
			name: "permission denied pull_request comment pending approval",
			runevent: info.Event{
				Organization:   "owner",
				Repository:     "repo",
				URL:            "https://example.com/owner/repo",
				SHA:            "123abc",
				EventType:      triggertype.PullRequest.String(),
				TriggerTarget:  triggertype.PullRequest,
				Sender:         "outsider",
				InstallationID: 1,
				Request:        request,
			},
			repositories: []*v1alpha1.Repository{{
				ObjectMeta: metav1.ObjectMeta{Name: "repo", Namespace: "ns"},
				Spec:       v1alpha1.RepositorySpec{URL: "https://example.com/owner/repo"},
			}},
			webhookSecret: "secret",
			wantRepoNil:   true,
			wantErr:       true,
			wantErrMsg:    "failed to run create status, user is not allowed to run the CI",
		},
		{
			name: "happy path",
			runevent: info.Event{
				Organization:   "owner",
				Repository:     "repo",
				URL:            "https://example.com/owner/repo",
				SHA:            "123abc",
				EventType:      triggertype.PullRequest.String(),
				TriggerTarget:  triggertype.PullRequest,
				InstallationID: 1,
				Sender:         "owner",
				Request:        request,
			},
			repositories: []*v1alpha1.Repository{{
				ObjectMeta: metav1.ObjectMeta{Name: "repo", Namespace: "ns"},
				Spec:       v1alpha1.RepositorySpec{URL: "https://example.com/owner/repo"},
			}},
			webhookSecret: "secret",
			wantRepoNil:   false,
			wantErr:       false,
		},
		{
			name: "no tekton dir skips pending approval for outsider",
			runevent: info.Event{
				Organization:   "owner",
				Repository:     "repo",
				URL:            "https://example.com/owner/repo",
				SHA:            "123abc",
				EventType:      triggertype.PullRequest.String(),
				TriggerTarget:  triggertype.PullRequest,
				Sender:         "outsider",
				InstallationID: 1,
				Request:        request,
			},
			repositories: []*v1alpha1.Repository{{
				ObjectMeta: metav1.ObjectMeta{Name: "repo", Namespace: "ns"},
				Spec:       v1alpha1.RepositorySpec{URL: "https://example.com/owner/repo"},
			}},
			webhookSecret: "secret",
			setup: func(t *testing.T, mux *http.ServeMux) {
				t.Helper()
				// root tree without a .tekton directory
				mux.HandleFunc("/repos/owner/repo/git/trees/123abc", func(rw http.ResponseWriter, _ *http.Request) {
					fmt.Fprint(rw, `{"sha":"123abc","tree":[{"path":"README.md","type":"blob","sha":"def456"}]}`)
				})
			},
			wantRepoNil: false,
			wantErr:     false,
		},
		{
			name: "cancel without tekton dir still requires authorization",
			runevent: info.Event{
				Organization:       "owner",
				Repository:         "repo",
				URL:                "https://example.com/owner/repo",
				SHA:                "123abc",
				EventType:          triggertype.PullRequest.String(),
				TriggerTarget:      triggertype.PullRequest,
				Sender:             "outsider",
				InstallationID:     1,
				CancelPipelineRuns: true,
				Request:            request,
			},
			repositories: []*v1alpha1.Repository{{
				ObjectMeta: metav1.ObjectMeta{Name: "repo", Namespace: "ns"},
				Spec:       v1alpha1.RepositorySpec{URL: "https://example.com/owner/repo"},
			}},
			webhookSecret: "secret",
			setup: func(t *testing.T, mux *http.ServeMux) {
				t.Helper()
				// root tree without a .tekton directory
				mux.HandleFunc("/repos/owner/repo/git/trees/123abc", func(rw http.ResponseWriter, _ *http.Request) {
					fmt.Fprint(rw, `{"sha":"123abc","tree":[{"path":"README.md","type":"blob","sha":"def456"}]}`)
				})
			},
			wantRepoNil: true,
			wantErr:     true,
			wantErrMsg:  "failed to run create status, user is not allowed to run the CI",
		},
		{
			name: "happy path with ok-to-test comment status reporting",
			runevent: info.Event{
				Organization:  "owner",
				Repository:    "repo",
				URL:           "https://example.com/owner/repo",
				SHA:           "123abc",
				EventType:     opscomments.OkToTestCommentEventType.String(),
				TriggerTarget: triggertype.PullRequest,
				Sender:        "owner",
				Request:       request,
			},
			repositories: []*v1alpha1.Repository{{
				ObjectMeta: metav1.ObjectMeta{Name: "repo", Namespace: "ns"},
				Spec: v1alpha1.RepositorySpec{
					URL: "https://example.com/owner/repo",
					GitProvider: &v1alpha1.GitProvider{
						Secret: &v1alpha1.Secret{
							Name: "secret",
						},
						WebhookSecret: &v1alpha1.Secret{
							Name: "webhook-secret",
						},
					},
				},
			}},
			webhookSecret: "secret",
			wantRepoNil:   false,
			wantErr:       false,
		},
	}

	pacInfo := &info.PacOpts{Settings: settings.DefaultSettings()}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseCtx, _ := rtesting.SetupFakeContext(t)
			ctx := info.StoreNS(baseCtx, "pac")

			ghClient, mux, _, teardown := ghtesthelper.SetupGH()
			defer teardown()

			// commit endpoint
			commitPath := fmt.Sprintf("/repos/%s/%s/git/commits/%s", tt.runevent.Organization, tt.runevent.Repository, tt.runevent.SHA)
			mux.HandleFunc(commitPath, func(rw http.ResponseWriter, _ *http.Request) {
				if tt.runevent.SHA == "" {
					rw.WriteHeader(http.StatusNotFound)
					return
				}
				fmt.Fprint(rw, `{"sha":"123abc","html_url":"https://example.com/commit/123abc","message":"msg"}`)
			})

			// org members empty
			mux.HandleFunc(fmt.Sprintf("/orgs/%s/members", tt.runevent.Organization), func(rw http.ResponseWriter, _ *http.Request) { fmt.Fprint(rw, `[]`) })
			// collaborator check – return 404 for non‐collaborator sender when defined
			if tt.runevent.Sender != "" && tt.runevent.Sender != tt.runevent.Organization {
				mux.HandleFunc(
					fmt.Sprintf("/repos/%s/%s/collaborators/%s", tt.runevent.Organization, tt.runevent.Repository, tt.runevent.Sender),
					func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(http.StatusNotFound) },
				)
			}
			// status endpoint stub (used when CreateStatus is called)
			mux.HandleFunc(
				fmt.Sprintf("/repos/%s/%s/statuses/%s", tt.runevent.Organization, tt.runevent.Repository, tt.runevent.SHA),
				func(rw http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					a := struct {
						State string `json:"state"`
					}{}
					err := json.Unmarshal(body, &a)
					assert.NilError(t, err)
					assert.Equal(t, a.State, "success")
					fmt.Fprint(rw, `{}`)
				},
			)
			if tt.setup != nil {
				tt.setup(t, mux)
			}

			vcx := &ghprovider.Provider{Token: new("token"), Logger: logger}
			vcx.SetGithubClient(ghClient)
			vcx.SetPacInfo(pacInfo)

			k8int := &kitesthelper.KinterfaceTest{GetSecretResult: map[string]string{"pipelines-as-code-secret": tt.webhookSecret, "secret": "token", "webhook-secret": "secret"}}

			stdata, _ := testclient.SeedTestData(t, ctx, testclient.Data{Repositories: tt.repositories /*Secret: []*corev1.Secret{secret}*/})
			in := info.NewInfo()
			cs := &params.Run{
				Info: in,
				Clients: clients.Clients{
					PipelineAsCode: stdata.PipelineAsCode,
					Kube:           stdata.Kube,
					Tekton:         stdata.Pipeline,
					Log:            logger,
				},
			}
			cs.Clients.SetConsoleUI(consoleui.FallBackConsole{})

			ev := tt.runevent
			ev.Provider = &info.Provider{Token: "token", WebhookSecret: tt.webhookSecret}

			p := NewPacs(&ev, vcx, cs, pacInfo, k8int, logger, nil)
			repo, err := p.verifyRepoAndUser(ctx)
			assert.Assert(t, (err != nil) == tt.wantErr, "unexpected error: %v", err)

			if tt.wantErr {
				assert.ErrorContains(t, err, tt.wantErrMsg)
			}

			if tt.wantRepoNil {
				assert.Assert(t, repo == nil)
			} else {
				assert.Assert(t, repo != nil)
			}
		})
	}
}
