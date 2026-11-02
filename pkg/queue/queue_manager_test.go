package queue

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tektoncd/pipeline/pkg/apis/pipeline/v1beta1"
	"knative.dev/pkg/apis"

	"github.com/jonboulle/clockwork"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/keys"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/v1alpha1"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/formatting"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/kubeinteraction"
	testclient "github.com/openshift-pipelines/pipelines-as-code/pkg/test/clients"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	"go.uber.org/zap"
	zapobserver "go.uber.org/zap/zaptest/observer"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	duckv1 "knative.dev/pkg/apis/duck/v1"
	rtesting "knative.dev/pkg/reconciler/testing"
)

func TestSomeoneElseSetPendingWithNoConcurrencyLimit(t *testing.T) {
	observer, _ := zapobserver.New(zap.InfoLevel)
	logger := zap.New(observer).Sugar()

	qm := NewManager(logger)
	repo := newTestRepo(1)
	// unset concurrency limit
	repo.Spec.ConcurrencyLimit = nil

	pr := newTestPR("first", time.Now(), nil, nil, tektonv1.PipelineRunSpec{})
	// set to pending
	pr.Status.Conditions = duckv1.Conditions{
		{
			Type:   apis.ConditionSucceeded,
			Reason: v1beta1.PipelineRunReasonPending.String(),
		},
	}
	started, err := qm.AddListToRunningQueue(repo, []string{PrKey(pr)})
	assert.NilError(t, err)
	assert.Equal(t, len(started), 1)
}

func TestAddToPendingQueueDirectly(t *testing.T) {
	observer, _ := zapobserver.New(zap.InfoLevel)
	logger := zap.New(observer).Sugar()

	qm := NewManager(logger)
	repo := newTestRepo(1)
	// unset concurrency limit
	repo.Spec.ConcurrencyLimit = nil

	pr := newTestPR("first", time.Now(), nil, nil, tektonv1.PipelineRunSpec{})
	// set to pending
	pr.Status.Conditions = duckv1.Conditions{
		{
			Type:   apis.ConditionSucceeded,
			Reason: v1beta1.PipelineRunReasonPending.String(),
		},
	}
	err := qm.AddToPendingQueue(repo, []string{PrKey(pr)})
	assert.NilError(t, err)

	sema := qm.queueMap[RepoKey(repo)]
	assert.Equal(t, len(sema.getCurrentPending()), 1)
}

func TestNewManagerForList(t *testing.T) {
	observer, _ := zapobserver.New(zap.InfoLevel)
	logger := zap.New(observer).Sugar()

	qm := NewManager(logger)

	// repository for which pipelineRun are created
	repo := newTestRepo(1)

	// first pipelineRun
	prFirst := newTestPR("first", time.Now(), nil, nil, tektonv1.PipelineRunSpec{})

	// added to queue, as there is only one should start
	started, err := qm.AddListToRunningQueue(repo, []string{PrKey(prFirst)})
	assert.NilError(t, err)
	assert.Equal(t, len(started), 1)

	// removing the running from queue
	assert.Equal(t, qm.RemoveAndTakeItemFromQueue(repo, prFirst), "")

	// adding another 2 pipelineRun, limit is 1 so this will be added to pending queue and
	// then one will be started
	prSecond := newTestPR("second", time.Now().Add(1*time.Second), nil, nil, tektonv1.PipelineRunSpec{})
	prThird := newTestPR("third", time.Now().Add(7*time.Second), nil, nil, tektonv1.PipelineRunSpec{})

	started, err = qm.AddListToRunningQueue(repo, []string{PrKey(prSecond), PrKey(prThird)})
	assert.NilError(t, err)
	assert.Equal(t, len(started), 1)
	// as per the list, 2nd must be started
	assert.Equal(t, started[0], PrKey(prSecond))

	// adding 2 more, will be going to pending queue
	prFourth := newTestPR("fourth", time.Now().Add(5*time.Second), nil, nil, tektonv1.PipelineRunSpec{})
	prFifth := newTestPR("fifth", time.Now().Add(4*time.Second), nil, nil, tektonv1.PipelineRunSpec{})

	started, err = qm.AddListToRunningQueue(repo, []string{PrKey(prFourth), PrKey(prFifth)})
	assert.NilError(t, err)
	assert.Equal(t, len(started), 0)

	// removing 2nd from queue, which means it should start 3rd
	assert.Equal(t, qm.RemoveAndTakeItemFromQueue(repo, prSecond), PrKey(prThird))

	// changing the concurrency limit to 2
	repo.Spec.ConcurrencyLimit = intPtr(2)

	prSixth := newTestPR("sixth", time.Now().Add(7*time.Second), nil, nil, tektonv1.PipelineRunSpec{})
	prSeventh := newTestPR("seventh", time.Now().Add(5*time.Second), nil, nil, tektonv1.PipelineRunSpec{})
	prEight := newTestPR("eight", time.Now().Add(4*time.Second), nil, nil, tektonv1.PipelineRunSpec{})

	started, err = qm.AddListToRunningQueue(repo, []string{PrKey(prSixth), PrKey(prSeventh), PrKey(prEight)})
	assert.NilError(t, err)
	// third is running, but limit is changed now, so one more should be moved to running
	assert.Equal(t, len(started), 1)
	assert.Equal(t, started[0], PrKey(prFourth))
}

func TestNewManagerReListing(t *testing.T) {
	observer, _ := zapobserver.New(zap.InfoLevel)
	logger := zap.New(observer).Sugar()

	qm := NewManager(logger)

	// repository for which pipelineRun are created
	repo := newTestRepo(2)

	prFirst := newTestPR("first", time.Now(), nil, nil, tektonv1.PipelineRunSpec{})
	prSecond := newTestPR("second", time.Now().Add(1*time.Second), nil, nil, tektonv1.PipelineRunSpec{})
	prThird := newTestPR("third", time.Now().Add(7*time.Second), nil, nil, tektonv1.PipelineRunSpec{})

	// added to queue, as there is only one should start
	started, err := qm.AddListToRunningQueue(repo, []string{PrKey(prFirst), PrKey(prSecond), PrKey(prThird)})
	assert.NilError(t, err)
	assert.Equal(t, len(started), 2)

	// if first is running and other pipelineRuns are reconciling
	// then adding again shouldn't have any effect
	started, err = qm.AddListToRunningQueue(repo, []string{PrKey(prFirst), PrKey(prSecond), PrKey(prThird)})
	assert.NilError(t, err)
	assert.Equal(t, len(started), 0)

	// again
	started, err = qm.AddListToRunningQueue(repo, []string{PrKey(prFirst), PrKey(prSecond), PrKey(prThird)})
	assert.NilError(t, err)
	assert.Equal(t, len(started), 0)

	// still there should only one running and 2 in pending
	assert.Equal(t, len(qm.RunningPipelineRuns(repo)), 2)
	assert.Equal(t, len(qm.QueuedPipelineRuns(repo)), 1)
	// assert.Equal(t, qm.QueuedPipelineRuns(repo)[0], "test-ns/third")

	// a new request comes
	prFourth := newTestPR("fourth", time.Now(), nil, nil, tektonv1.PipelineRunSpec{})
	prFifth := newTestPR("fifth", time.Now().Add(1*time.Second), nil, nil, tektonv1.PipelineRunSpec{})
	prSixths := newTestPR("sixth", time.Now().Add(7*time.Second), nil, nil, tektonv1.PipelineRunSpec{})

	started, err = qm.AddListToRunningQueue(repo, []string{PrKey(prFourth), PrKey(prFifth), PrKey(prSixths)})
	assert.NilError(t, err)
	assert.Equal(t, len(started), 0)

	assert.Equal(t, len(qm.RunningPipelineRuns(repo)), 2)
	assert.Equal(t, len(qm.QueuedPipelineRuns(repo)), 4)
}

func newTestRepo(limit int) *v1alpha1.Repository {
	return &v1alpha1.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test-ns",
		},
		Spec: v1alpha1.RepositorySpec{
			ConcurrencyLimit: intPtr(limit),
		},
	}
}

var intPtr = func(val int) *int { return &val }

func newTestPR(name string, time time.Time, labels, annotations map[string]string, spec tektonv1.PipelineRunSpec) *tektonv1.PipelineRun {
	return &tektonv1.PipelineRun{
		TypeMeta: metav1.TypeMeta{},
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         "test-ns",
			CreationTimestamp: metav1.Time{Time: time},
			Labels:            labels,
			Annotations:       annotations,
		},
		Spec:   spec,
		Status: tektonv1.PipelineRunStatus{},
	}
}

func TestQueueManagerInitQueues(t *testing.T) {
	ctx, _ := rtesting.SetupFakeContext(t)
	observer, _ := zapobserver.New(zap.InfoLevel)
	logger := zap.New(observer).Sugar()
	cw := clockwork.NewFakeClock()

	// keys.Repository is set on every PipelineRun PaC creates, and InitQueues
	// selects on it, so the fixtures carry it too.
	startedLabel := map[string]string{
		keys.State:      kubeinteraction.StateStarted,
		keys.Repository: "test",
	}
	queuedLabel := map[string]string{
		keys.State:      kubeinteraction.StateQueued,
		keys.Repository: "test",
	}

	repo := newTestRepo(1)

	queuedAnnotations := map[string]string{
		keys.ExecutionOrder: "test-ns/first,test-ns/second,test-ns/third",
		keys.State:          kubeinteraction.StateQueued,
	}
	startedAnnotations := map[string]string{
		keys.ExecutionOrder: "test-ns/first,test-ns/second,test-ns/third",
		keys.State:          kubeinteraction.StateStarted,
	}
	firstPR := newTestPR("first", cw.Now(), startedLabel, startedAnnotations, tektonv1.PipelineRunSpec{})
	secondPR := newTestPR("second", cw.Now().Add(5*time.Second), queuedLabel, queuedAnnotations, tektonv1.PipelineRunSpec{
		Status: tektonv1.PipelineRunSpecStatusPending,
	})
	thirdPR := newTestPR("third", cw.Now().Add(3*time.Second), queuedLabel, queuedAnnotations, tektonv1.PipelineRunSpec{
		Status: tektonv1.PipelineRunSpecStatusPending,
	})

	tdata := testclient.Data{
		Repositories: []*v1alpha1.Repository{repo},
		PipelineRuns: []*tektonv1.PipelineRun{firstPR, secondPR, thirdPR},
	}
	stdata, _ := testclient.SeedTestData(t, ctx, tdata)

	qm := NewManager(logger)

	err := qm.InitQueues(ctx, stdata.Pipeline, stdata.PipelineAsCode)
	assert.NilError(t, err)

	// queues are built
	sema := qm.queueMap[RepoKey(repo)]
	assert.Equal(t, len(sema.getCurrentPending()), 2)
	assert.Equal(t, len(sema.getCurrentRunning()), 1)

	// now if first is completed and removed from running queue
	// then second must start as per execution order
	qm.RemoveAndTakeItemFromQueue(repo, firstPR)
	assert.Equal(t, sema.getCurrentRunning()[0], PrKey(secondPR))
	assert.Equal(t, sema.getCurrentPending()[0], PrKey(thirdPR))

	// list current running pipelineRuns for repo
	runs := qm.RunningPipelineRuns(repo)
	assert.Equal(t, len(runs), 1)
	// list current pending pipelineRuns for repo
	runs = qm.QueuedPipelineRuns(repo)
	assert.Equal(t, len(runs), 1)
}

func TestFilterPipelineRunByInProgress(t *testing.T) {
	ctx, _ := rtesting.SetupFakeContext(t)
	ns := "test-ns"

	// Create a fake Tekton client
	pipelineRuns := []*tektonv1.PipelineRun{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pr1",
				Namespace: ns,
				Annotations: map[string]string{
					keys.State: kubeinteraction.StateQueued,
				},
			},
			Spec: tektonv1.PipelineRunSpec{
				Status: tektonv1.PipelineRunSpecStatusPending,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pr2",
				Namespace: ns,
				Annotations: map[string]string{
					keys.State: kubeinteraction.StateCompleted,
				},
			},
			Spec: tektonv1.PipelineRunSpec{
				Status: tektonv1.PipelineRunSpecStatusPending,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pr3",
				Namespace: ns,
				Annotations: map[string]string{
					keys.State: kubeinteraction.StateQueued,
				},
			},
			Spec: tektonv1.PipelineRunSpec{
				Status: tektonv1.PipelineRunSpecStatusCancelled,
			},
		},
	}

	tdata := testclient.Data{
		Namespaces: []*corev1.Namespace{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: ns,
				},
			},
		},
		PipelineRuns: pipelineRuns,
	}

	orderList := make([]string, len(pipelineRuns))
	for i, pr := range pipelineRuns {
		orderList[i] = fmt.Sprintf("%s/%s", ns, pr.GetName())
	}
	stdata, _ := testclient.SeedTestData(t, ctx, tdata)
	filtered, err := FilterPipelineRunByState(ctx, stdata.Pipeline, orderList, tektonv1.PipelineRunSpecStatusPending, kubeinteraction.StateQueued)
	assert.NilError(t, err)
	expected := []string{"test-ns/pr1"}
	assert.DeepEqual(t, filtered, expected)
}

// TestFilterPipelineRunByStateSkipsMalformedKeys asserts that a malformed
// entry in the execution-order annotation is skipped rather than panicking.
// The annotation is user-editable, and this function runs inside InitQueues at
// watcher startup, so a panic here is a persistent CrashLoopBackOff for the
// whole cluster, not one dropped reconcile.
func TestFilterPipelineRunByStateSkipsMalformedKeys(t *testing.T) {
	ctx, _ := rtesting.SetupFakeContext(t)
	ns := "test-ns"

	pipelineRuns := []*tektonv1.PipelineRun{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "valid",
				Namespace: ns,
				Annotations: map[string]string{
					keys.State: kubeinteraction.StateQueued,
				},
			},
			Spec: tektonv1.PipelineRunSpec{
				Status: tektonv1.PipelineRunSpecStatusPending,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "padded",
				Namespace: ns,
				Annotations: map[string]string{
					keys.State: kubeinteraction.StateQueued,
				},
			},
			Spec: tektonv1.PipelineRunSpec{
				Status: tektonv1.PipelineRunSpecStatusPending,
			},
		},
	}
	stdata, _ := testclient.SeedTestData(t, ctx, testclient.Data{
		Namespaces:   []*corev1.Namespace{{ObjectMeta: metav1.ObjectMeta{Name: ns}}},
		PipelineRuns: pipelineRuns,
	})

	orderList := []string{
		"",                 // strings.Split("", ",") yields this
		"no-slash",         // missing namespace separator
		"/name-only",       // empty namespace
		"ns-only/",         // empty name
		"too/many/slashes", // name would contain a slash
		// Surrounding whitespace is tolerated and points at a distinct run, so
		// the expected result does not depend on the same key appearing twice.
		"  " + ns + " / padded  ",
		ns + "/valid",
	}
	filtered, err := FilterPipelineRunByState(ctx, stdata.Pipeline, orderList, tektonv1.PipelineRunSpecStatusPending, kubeinteraction.StateQueued)
	assert.NilError(t, err)
	assert.DeepEqual(t, filtered, []string{ns + "/padded", ns + "/valid"})
}

// TestQueueManagerInitQueuesSkipsPipelineRunsWithoutOrder asserts that a
// PipelineRun without an execution-order annotation is skipped rather than
// aborting the whole initialization. The order-less runs are deliberately the
// oldest ones so they sort first and would short-circuit everything after them.
func TestQueueManagerInitQueuesSkipsPipelineRunsWithoutOrder(t *testing.T) {
	ctx, _ := rtesting.SetupFakeContext(t)
	observer, _ := zapobserver.New(zap.InfoLevel)
	logger := zap.New(observer).Sugar()
	cw := clockwork.NewFakeClock()

	startedLabel := map[string]string{keys.State: kubeinteraction.StateStarted, keys.Repository: "test"}
	queuedLabel := map[string]string{keys.State: kubeinteraction.StateQueued, keys.Repository: "test"}

	repo := newTestRepo(1)

	// oldest started run, no execution-order annotation
	noOrderStarted := newTestPR("no-order-started", cw.Now(), startedLabel,
		map[string]string{keys.State: kubeinteraction.StateStarted}, tektonv1.PipelineRunSpec{})
	started := newTestPR("started", cw.Now().Add(1*time.Second), startedLabel, map[string]string{
		keys.ExecutionOrder: "test-ns/started",
		keys.State:          kubeinteraction.StateStarted,
	}, tektonv1.PipelineRunSpec{})

	// oldest queued run, no execution-order annotation
	noOrderQueued := newTestPR("no-order-queued", cw.Now().Add(2*time.Second), queuedLabel,
		map[string]string{keys.State: kubeinteraction.StateQueued},
		tektonv1.PipelineRunSpec{Status: tektonv1.PipelineRunSpecStatusPending})
	queued := newTestPR("queued", cw.Now().Add(3*time.Second), queuedLabel, map[string]string{
		keys.ExecutionOrder: "test-ns/queued",
		keys.State:          kubeinteraction.StateQueued,
	}, tektonv1.PipelineRunSpec{Status: tektonv1.PipelineRunSpecStatusPending})

	stdata, _ := testclient.SeedTestData(t, ctx, testclient.Data{
		Repositories: []*v1alpha1.Repository{repo},
		PipelineRuns: []*tektonv1.PipelineRun{noOrderStarted, started, noOrderQueued, queued},
	})

	qm := NewManager(logger)
	assert.NilError(t, qm.InitQueues(ctx, stdata.Pipeline, stdata.PipelineAsCode))

	sema, found := qm.queueMap[RepoKey(repo)]
	assert.Assert(t, found, "queue was not built for the repository")
	assert.Equal(t, len(sema.getCurrentRunning()), 1)
	assert.Equal(t, sema.getCurrentRunning()[0], PrKey(started))
	assert.Equal(t, len(sema.getCurrentPending()), 1)
	assert.Equal(t, sema.getCurrentPending()[0], PrKey(queued))
}

// TestQueueManagerConcurrentRepositoryAccess exercises the manager from several
// goroutines at once, the way the reconciler does when knative runs it with a
// concurrency above one. Without a lock around every access to queueMap this
// aborts the process with "fatal error: concurrent map read and map write".
func TestQueueManagerConcurrentRepositoryAccess(t *testing.T) {
	observer, _ := zapobserver.New(zap.InfoLevel)
	qm := NewManager(zap.New(observer).Sugar())

	const repos = 100
	var wg sync.WaitGroup
	for i := range repos {
		repo := newTestRepo(1)
		repo.Name = fmt.Sprintf("repo-%d", i)
		pr := newTestPR(fmt.Sprintf("pr-%d", i), time.Now(), nil, nil, tektonv1.PipelineRunSpec{})
		pr.Namespace = repo.Namespace

		wg.Add(3)
		go func() {
			defer wg.Done()
			_, _ = qm.AddListToRunningQueue(repo, []string{PrKey(pr)})
		}()
		go func() {
			defer wg.Done()
			qm.RemoveAndTakeItemFromQueue(repo, pr)
		}()
		go func() {
			defer wg.Done()
			qm.RemoveRepository(repo)
		}()
	}
	wg.Wait()

	// the manager must still be usable afterwards
	survivor := newTestRepo(1)
	survivor.Name = "survivor"
	acquired, err := qm.AddListToRunningQueue(survivor, []string{"test-ns/survivor-pr"})
	assert.NilError(t, err)
	assert.DeepEqual(t, acquired, []string{"test-ns/survivor-pr"})
}

// TestCheckAndUpdateSemaphoreSizeHandlesRemovedLimit is a regression test for
// a nil-pointer dereference: checkAndUpdateSemaphoreSize only runs once a
// semaphore already exists for a repository, so a test that sets
// ConcurrencyLimit to nil before the semaphore is first created (as the other
// tests in this file do) never exercises this guard. Here the semaphore is
// created with a limit first, and only then is the limit removed, which is
// what actually reaches checkAndUpdateSemaphoreSize's nil check.
func TestCheckAndUpdateSemaphoreSizeHandlesRemovedLimit(t *testing.T) {
	observer, _ := zapobserver.New(zap.InfoLevel)
	qm := NewManager(zap.New(observer).Sugar())

	repo := newTestRepo(1)
	_, err := qm.getSemaphore(repo)
	assert.NilError(t, err)

	repo.Spec.ConcurrencyLimit = nil
	sema, err := qm.getSemaphore(repo)
	assert.NilError(t, err)
	assert.Equal(t, sema.getLimit(), 0, "a removed limit must be treated as unlimited")
}

func TestQueueManagerMissingQueues(t *testing.T) {
	observer, _ := zapobserver.New(zap.InfoLevel)
	qm := NewManager(zap.New(observer).Sugar())
	repo := newTestRepo(1)
	pr := newTestPR("missing", time.Now(), nil, nil, tektonv1.PipelineRunSpec{})

	tests := []struct {
		name string
		run  func() any
		want any
	}{
		{
			name: "remove from missing queue",
			run:  func() any { return qm.RemoveFromQueue(RepoKey(repo), PrKey(pr)) },
			want: false,
		},
		{
			name: "remove and take from missing queue",
			run:  func() any { return qm.RemoveAndTakeItemFromQueue(repo, pr) },
			want: "",
		},
		{
			name: "queued runs from missing queue",
			run:  func() any { return qm.QueuedPipelineRuns(repo) },
			want: []string{},
		},
		{
			name: "running runs from missing queue",
			run:  func() any { return qm.RunningPipelineRuns(repo) },
			want: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.DeepEqual(t, tt.run(), tt.want)
		})
	}
}

func TestAddListToRunningQueueWithZeroLimitReturnsPending(t *testing.T) {
	observer, _ := zapobserver.New(zap.InfoLevel)
	qm := NewManager(zap.New(observer).Sugar())

	repo := newTestRepo(1)
	zero := 0
	repo.Spec.ConcurrencyLimit = &zero
	first := newTestPR("first", time.Now(), nil, nil, tektonv1.PipelineRunSpec{})
	second := newTestPR("second", time.Now().Add(time.Second), nil, nil, tektonv1.PipelineRunSpec{})

	started, err := qm.AddListToRunningQueue(repo, []string{PrKey(first), PrKey(second)})
	assert.NilError(t, err)
	assert.DeepEqual(t, started, []string{PrKey(first), PrKey(second)})
	assert.DeepEqual(t, qm.RunningPipelineRuns(repo), []string{})
}

func TestFilterPipelineRunByStateSkipsUnusableItems(t *testing.T) {
	ns := "test-ns"
	tests := []struct {
		name         string
		pipelineRuns []*tektonv1.PipelineRun
		orderList    []string
		wantedStatus string
		wantedState  string
		want         []string
	}{
		{
			name: "skips missing pipeline run",
			orderList: []string{
				ns + "/missing",
			},
			wantedState: kubeinteraction.StateQueued,
			want:        []string{},
		},
		{
			name: "skips pipeline run without state annotation",
			pipelineRuns: []*tektonv1.PipelineRun{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "no-state",
						Namespace: ns,
					},
				},
			},
			orderList:   []string{ns + "/no-state"},
			wantedState: kubeinteraction.StateQueued,
			want:        []string{},
		},
		{
			name: "matches state when status is not required",
			pipelineRuns: []*tektonv1.PipelineRun{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "started",
						Namespace: ns,
						Annotations: map[string]string{
							keys.State: kubeinteraction.StateStarted,
						},
					},
				},
			},
			orderList:   []string{ns + "/started"},
			wantedState: kubeinteraction.StateStarted,
			want:        []string{ns + "/started"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _ := rtesting.SetupFakeContext(t)
			stdata, _ := testclient.SeedTestData(t, ctx, testclient.Data{
				Namespaces:   []*corev1.Namespace{{ObjectMeta: metav1.ObjectMeta{Name: ns}}},
				PipelineRuns: tt.pipelineRuns,
			})

			got, err := FilterPipelineRunByState(ctx, stdata.Pipeline, tt.orderList, tt.wantedStatus, tt.wantedState)
			assert.NilError(t, err)
			assert.DeepEqual(t, got, tt.want)
		})
	}
}

func TestInitQueuesSkipsRepositoriesWithoutLimit(t *testing.T) {
	ctx, _ := rtesting.SetupFakeContext(t)
	observer, _ := zapobserver.New(zap.InfoLevel)
	qm := NewManager(zap.New(observer).Sugar())

	noLimitRepo := newTestRepo(1)
	noLimitRepo.Name = "no-limit"
	noLimitRepo.Spec.ConcurrencyLimit = nil
	zeroLimitRepo := newTestRepo(1)
	zeroLimitRepo.Name = "zero-limit"
	zero := 0
	zeroLimitRepo.Spec.ConcurrencyLimit = &zero

	stdata, _ := testclient.SeedTestData(t, ctx, testclient.Data{
		Repositories: []*v1alpha1.Repository{noLimitRepo, zeroLimitRepo},
	})
	assert.NilError(t, qm.InitQueues(ctx, stdata.Pipeline, stdata.PipelineAsCode))
	assert.Equal(t, 0, len(qm.queueMap))
}

// Repositories are commonly all declared in a single namespace, so rebuilding
// a queue has to tell them apart by label and not by namespace alone.
// Otherwise every Repository is seeded with every other Repository's runs,
// and since a run is only ever removed from its OWN queue, each foreign entry
// is added once and removed never - a Repository at concurrency_limit 1 ends
// up permanently blocked behind a phantom it never owned.
func TestInitQueuesDoesNotMixRepositoriesInSameNamespace(t *testing.T) {
	ctx, _ := rtesting.SetupFakeContext(t)
	observer, _ := zapobserver.New(zap.InfoLevel)
	qm := NewManager(zap.New(observer).Sugar())
	cw := clockwork.NewFakeClock()

	repoA := newTestRepo(1)
	repoA.Name = "repo-a"
	repoB := newTestRepo(1)
	repoB.Name = "repo-b"

	// Each repository has one started and one queued run, and each run's
	// execution order names only its own repository's runs.
	newRun := func(repo, name, state string, spec tektonv1.PipelineRunSpec) *tektonv1.PipelineRun {
		return newTestPR(name, cw.Now(),
			map[string]string{keys.State: state, keys.Repository: repo},
			map[string]string{
				keys.ExecutionOrder: fmt.Sprintf("test-ns/%s-started,test-ns/%s-queued", repo, repo),
				keys.State:          state,
			}, spec)
	}
	pending := tektonv1.PipelineRunSpec{Status: tektonv1.PipelineRunSpecStatusPending}

	stdata, _ := testclient.SeedTestData(t, ctx, testclient.Data{
		Repositories: []*v1alpha1.Repository{repoA, repoB},
		PipelineRuns: []*tektonv1.PipelineRun{
			newRun("repo-a", "repo-a-started", kubeinteraction.StateStarted, tektonv1.PipelineRunSpec{}),
			newRun("repo-a", "repo-a-queued", kubeinteraction.StateQueued, pending),
			newRun("repo-b", "repo-b-started", kubeinteraction.StateStarted, tektonv1.PipelineRunSpec{}),
			newRun("repo-b", "repo-b-queued", kubeinteraction.StateQueued, pending),
		},
	})

	assert.NilError(t, qm.InitQueues(ctx, stdata.Pipeline, stdata.PipelineAsCode))

	for _, repo := range []*v1alpha1.Repository{repoA, repoB} {
		sema, ok := qm.queueMap[RepoKey(repo)]
		assert.Assert(t, ok, "no queue built for %s", RepoKey(repo))
		assert.DeepEqual(t, sema.getCurrentRunning(), []string{"test-ns/" + repo.Name + "-started"})
		assert.DeepEqual(t, sema.getCurrentPending(), []string{"test-ns/" + repo.Name + "-queued"})
	}
}

func TestInitQueuesSkipsForeignRunsWhenRepositoryLabelsCollide(t *testing.T) {
	ctx, _ := rtesting.SetupFakeContext(t)
	observer, _ := zapobserver.New(zap.InfoLevel)
	qm := NewManager(zap.New(observer).Sugar())
	cw := clockwork.NewFakeClock()

	// CleanValueKubernetes keeps only the LAST 63 characters, so two
	// Repository names that end alike reduce to one label value and answer
	// each other's selector. Both names below are valid DNS subdomains.
	suffix := strings.Repeat("a", 56) + "-shared"
	assert.Equal(t, len(suffix), 63)

	repoA := newTestRepo(1)
	repoA.Name = "repo-a." + suffix
	repoB := newTestRepo(1)
	repoB.Name = "repo-b." + suffix

	label := formatting.CleanValueKubernetes(repoA.Name)
	assert.Equal(t, label, formatting.CleanValueKubernetes(repoB.Name),
		"the names must collide for this test to mean anything")

	// Every run carries the colliding label, as Pipelines-as-Code writes it,
	// and its own Repository name in the annotation, which does not collide.
	newRun := func(repo *v1alpha1.Repository, short, state string, spec tektonv1.PipelineRunSpec) *tektonv1.PipelineRun {
		return newTestPR(short, cw.Now(),
			map[string]string{keys.State: state, keys.Repository: label},
			map[string]string{
				keys.ExecutionOrder: fmt.Sprintf("test-ns/%s-started,test-ns/%s-queued", short[:6], short[:6]),
				keys.State:          state,
				keys.Repository:     repo.Name,
			}, spec)
	}
	pending := tektonv1.PipelineRunSpec{Status: tektonv1.PipelineRunSpecStatusPending}

	stdata, _ := testclient.SeedTestData(t, ctx, testclient.Data{
		Repositories: []*v1alpha1.Repository{repoA, repoB},
		PipelineRuns: []*tektonv1.PipelineRun{
			newRun(repoA, "repo-a-started", kubeinteraction.StateStarted, tektonv1.PipelineRunSpec{}),
			newRun(repoA, "repo-a-queued", kubeinteraction.StateQueued, pending),
			newRun(repoB, "repo-b-started", kubeinteraction.StateStarted, tektonv1.PipelineRunSpec{}),
			newRun(repoB, "repo-b-queued", kubeinteraction.StateQueued, pending),
		},
	})

	assert.NilError(t, qm.InitQueues(ctx, stdata.Pipeline, stdata.PipelineAsCode))

	for short, repo := range map[string]*v1alpha1.Repository{"repo-a": repoA, "repo-b": repoB} {
		sema, ok := qm.queueMap[RepoKey(repo)]
		assert.Assert(t, ok, "no queue built for %s", RepoKey(repo))
		assert.DeepEqual(t, sema.getCurrentRunning(), []string{"test-ns/" + short + "-started"})
		assert.DeepEqual(t, sema.getCurrentPending(), []string{"test-ns/" + short + "-queued"})
	}
}

func TestInitQueuesSkipsFinishedPipelineRuns(t *testing.T) {
	succeeded := func(status corev1.ConditionStatus) tektonv1.PipelineRunStatus {
		return tektonv1.PipelineRunStatus{
			Status: duckv1.Status{
				Conditions: duckv1.Conditions{{Type: apis.ConditionSucceeded, Status: status}},
			},
		}
	}

	tests := []struct {
		name        string
		spec        tektonv1.PipelineRunSpec
		status      tektonv1.PipelineRunStatus
		deleting    bool
		wantRunning bool
	}{
		{
			name:   "succeeded run with a stale started annotation",
			status: succeeded(corev1.ConditionTrue),
		},
		{
			name:   "failed run with a stale started annotation",
			status: succeeded(corev1.ConditionFalse),
		},
		{
			name:   "cancelled run with a stale started annotation",
			spec:   tektonv1.PipelineRunSpec{Status: tektonv1.PipelineRunSpecStatusCancelled},
			status: succeeded(corev1.ConditionUnknown),
		},
		{
			name:     "running run being deleted",
			status:   succeeded(corev1.ConditionUnknown),
			deleting: true,
		},
		{
			name:        "running run",
			status:      succeeded(corev1.ConditionUnknown),
			wantRunning: true,
		},
		{
			// still executing its finally tasks, so it does occupy a slot.
			name:        "gracefully cancelled run",
			spec:        tektonv1.PipelineRunSpec{Status: tektonv1.PipelineRunSpecStatusCancelledRunFinally},
			status:      succeeded(corev1.ConditionUnknown),
			wantRunning: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _ := rtesting.SetupFakeContext(t)
			observer, _ := zapobserver.New(zap.InfoLevel)
			qm := NewManager(zap.New(observer).Sugar())

			repo := newTestRepo(1)
			pr := newTestPR("first", time.Now(),
				map[string]string{
					keys.State:      kubeinteraction.StateStarted,
					keys.Repository: formatting.CleanValueKubernetes(repo.GetName()),
				},
				map[string]string{
					keys.ExecutionOrder: "test-ns/first",
					keys.State:          kubeinteraction.StateStarted,
				}, tt.spec)
			pr.Status = tt.status
			if tt.deleting {
				pr.DeletionTimestamp = &metav1.Time{Time: time.Now()}
				pr.Finalizers = []string{"pipelinesascode.tekton.dev/finalizer"}
			}

			stdata, _ := testclient.SeedTestData(t, ctx, testclient.Data{
				Repositories: []*v1alpha1.Repository{repo},
				PipelineRuns: []*tektonv1.PipelineRun{pr},
			})

			assert.NilError(t, qm.InitQueues(ctx, stdata.Pipeline, stdata.PipelineAsCode))

			running := qm.RunningPipelineRuns(repo)
			if !tt.wantRunning {
				assert.Equal(t, 0, len(running), "finished pipelineRun still holds a concurrency slot")
				return
			}
			assert.DeepEqual(t, []string{PrKey(pr)}, running)
		})
	}
}
