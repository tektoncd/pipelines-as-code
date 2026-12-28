package queue

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/keys"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/v1alpha1"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/formatting"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/generated/clientset/versioned"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/kubeinteraction"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/sort"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	versioned2 "github.com/tektoncd/pipeline/pkg/client/clientset/versioned"
	"go.uber.org/zap"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"knative.dev/pkg/logging"
)

const (
	creationTimestamp = "{.metadata.creationTimestamp}"
)

type Manager struct {
	queueMap   map[string]Semaphore
	admissions map[string]map[string]*admissionState
	claims     map[string]map[string]*admissionState
	lock       *sync.Mutex
	logger     *zap.SugaredLogger
}

func NewManager(logger *zap.SugaredLogger) *Manager {
	return &Manager{
		queueMap:   make(map[string]Semaphore),
		admissions: make(map[string]map[string]*admissionState),
		claims:     make(map[string]map[string]*admissionState),
		lock:       &sync.Mutex{},
		logger:     logger,
	}
}

// getSemaphore returns existing semaphore created for repository or create
// a new one with limit provided in repository
// Semaphore: nothing but a waiting and a running queue for a repository
// with limit deciding how many should be running at a time.
func (qm *Manager) getSemaphore(repo *v1alpha1.Repository) (Semaphore, error) {
	repoKey := RepoKey(repo)

	if sema, found := qm.queueMap[repoKey]; found {
		if err := qm.checkAndUpdateSemaphoreSize(repo, sema); err != nil {
			return nil, err
		}
		return sema, nil
	}

	// create a new semaphore; can't assume callers have checked that ConcurrencyLimit is set
	limit := 0
	if repo.Spec.ConcurrencyLimit != nil {
		limit = *repo.Spec.ConcurrencyLimit
	}
	qm.queueMap[repoKey] = newSemaphore(repoKey, limit)

	return qm.queueMap[repoKey], nil
}

func (qm *Manager) checkAndUpdateSemaphoreSize(repo *v1alpha1.Repository, semaphore Semaphore) error {
	// a repository whose concurrency limit has been removed is treated as unlimited,
	// which the semaphore models as a limit of zero.
	limit := 0
	if repo.Spec.ConcurrencyLimit != nil {
		limit = *repo.Spec.ConcurrencyLimit
	}
	if limit != semaphore.getLimit() {
		if semaphore.resize(limit) {
			return nil
		}
		return fmt.Errorf("failed to resize semaphore")
	}
	return nil
}

// AddListToRunningQueue adds the pipelineRun to the waiting queue of the repository
// and if it is at the top and ready to run which means currently running pipelineRun < limit
// then move it to running queue
// This adds the pipelineRuns in the same order as in the list.
func (qm *Manager) AddListToRunningQueue(repo *v1alpha1.Repository, list []string) ([]string, error) {
	qm.lock.Lock()
	defer qm.lock.Unlock()

	sema, err := qm.getSemaphore(repo)
	if err != nil {
		return []string{}, err
	}

	for _, pr := range list {
		if sema.addToQueue(pr, time.Now()) {
			qm.logger.Infof("added pipelineRun (%s) to running queue for repository (%s)", pr, RepoKey(repo))
		}
	}

	// it is possible something besides PAC set the PipelineRun to Pending; if concurrency limit has not
	// been set, return all the pending PipelineRuns; also, if the limit is zero, that also means do not throttle,
	// so we return all the PipelinesRuns, the for loop below skips that case as well
	if repo.Spec.ConcurrencyLimit == nil || *repo.Spec.ConcurrencyLimit == 0 {
		return sema.getCurrentPending(), nil
	}

	acquiredList := []string{}
	for i := 0; i < *repo.Spec.ConcurrencyLimit; i++ {
		acquired := qm.acquireUnowned(RepoKey(repo), sema)
		if acquired != "" {
			qm.logger.Infof("moved (%s) to running for repository (%s)", acquired, RepoKey(repo))
			acquiredList = append(acquiredList, acquired)
		}
	}

	return acquiredList, nil
}

func (qm *Manager) AddToPendingQueue(repo *v1alpha1.Repository, list []string) error {
	qm.lock.Lock()
	defer qm.lock.Unlock()

	sema, err := qm.getSemaphore(repo)
	if err != nil {
		return err
	}

	for _, pr := range list {
		if sema.addToPendingQueue(pr, time.Now()) {
			qm.logger.Infof("added pipelineRun (%s) to pending queue for repository (%s)", pr, RepoKey(repo))
		}
	}
	return nil
}

func (qm *Manager) RemoveFromQueue(repoKey, prKey string) bool {
	qm.lock.Lock()
	defer qm.lock.Unlock()

	return qm.removeFromQueue(repoKey, prKey)
}

// removeFromQueue must be called with qm.lock held.
func (qm *Manager) removeFromQueue(repoKey, prKey string) bool {
	sema, found := qm.queueMap[repoKey]
	if !found {
		return false
	}

	if state := qm.claims[repoKey][prKey]; state != nil {
		state.done = true
	}
	qm.forgetCandidate(repoKey, prKey)
	sema.release(prKey)
	sema.removeFromQueue(prKey)
	qm.logger.Infof("removed (%s) for repository (%s)", prKey, repoKey)
	return true
}

func (qm *Manager) RemoveAndTakeItemFromQueue(repo *v1alpha1.Repository, run *tektonv1.PipelineRun) string {
	qm.lock.Lock()
	defer qm.lock.Unlock()

	repoKey := RepoKey(repo)
	prKey := PrKey(run)
	if !qm.removeFromQueue(repoKey, prKey) {
		return ""
	}
	sema, found := qm.queueMap[repoKey]
	if !found {
		return ""
	}

	if next := qm.acquireUnowned(repoKey, sema); next != "" {
		qm.logger.Infof("moved (%s) to running for repository (%s)", next, repoKey)
		return next
	}
	return ""
}

// FilterPipelineRunByInProgress filters the given list of PipelineRun names to only include those
// that are in a "queued" state and have a pending status. It retrieves the PipelineRun objects
// from the Tekton API and checks their annotations and status to determine if they should be included.
//
// Returns A list of PipelineRun names that are in a "queued" state and have a pending status.
func FilterPipelineRunByState(ctx context.Context, tekton versioned2.Interface, orderList []string, wantedStatus, wantedState string) ([]string, error) {
	orderedList := []string{}
	for _, prName := range orderList {
		// The list comes straight from a user-editable annotation, so a
		// malformed entry must be skipped, not indexed: a panic here takes
		// down the whole watcher, and from InitQueues it does so on every
		// restart.
		namespace, name, ok := SplitPrKey(prName)
		if !ok {
			logging.FromContext(ctx).Warnf("ignoring malformed execution-order entry %q", prName)
			continue
		}
		pr, err := tekton.TektonV1().PipelineRuns(namespace).Get(ctx, name, v1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("cannot read execution-order pipelineRun %s: %w", prName, err)
		}

		if pr.IsDone() || pr.IsCancelled() || pr.DeletionTimestamp != nil {
			continue
		}

		state, exist := pr.GetAnnotations()[keys.State]
		if !exist {
			continue
		}

		if state == wantedState {
			if wantedStatus != "" && pr.Spec.Status != tektonv1.PipelineRunSpecStatus(wantedStatus) {
				continue
			}
			orderedList = append(orderedList, namespace+"/"+name)
		}
	}
	return orderedList, nil
}

// ownedBy reports whether a PipelineRun belongs to this Repository.
//
// The repository label is formatting.CleanValueKubernetes(name), which keeps
// only the last 63 characters of a longer name, so two Repositories whose
// names share a 63-character suffix answer each other's label selector. The
// annotation carries the name unaltered, so it resolves what the label cannot.
//
// A run without the annotation is kept: the label selector has already
// narrowed the list, and dropping it would leave a genuine run unqueued.
func ownedBy(pr *tektonv1.PipelineRun, repo *v1alpha1.Repository) bool {
	name, ok := pr.GetAnnotations()[keys.Repository]
	return !ok || name == repo.GetName()
}

// InitQueues rebuild all the queues for all repository if concurrency is defined before
// reconciler started reconciling them.
func (qm *Manager) InitQueues(ctx context.Context, tekton versioned2.Interface, pac versioned.Interface) error {
	// Reconstruction runs before workers start; no old ownership survives it.
	qm.lock.Lock()
	qm.queueMap = make(map[string]Semaphore)
	qm.admissions = make(map[string]map[string]*admissionState)
	qm.claims = make(map[string]map[string]*admissionState)
	qm.lock.Unlock()
	// fetch all repos
	repos, err := pac.PipelinesascodeV1alpha1().Repositories("").List(ctx, v1.ListOptions{})
	if err != nil {
		return err
	}

	// pipelineRuns from the namespace where repository is present
	// those are required for creating queues
	for _, repo := range repos.Items {
		if repo.Spec.ConcurrencyLimit == nil || *repo.Spec.ConcurrencyLimit == 0 {
			continue
		}

		// Several Repositories commonly share one namespace, so the runs have
		// to be selected by repository as well: a run belonging to another
		// Repository is only ever removed from ITS OWN queue, so seeding it
		// here would leave an entry that is added once and removed never.
		repoSelector := fmt.Sprintf("%s=%s", keys.Repository, formatting.CleanValueKubernetes(repo.GetName()))

		// add all pipelineRuns in started state to pending queue
		prs, err := tekton.TektonV1().PipelineRuns(repo.Namespace).
			List(ctx, v1.ListOptions{
				LabelSelector: fmt.Sprintf("%s,%s=%s", repoSelector, keys.State, kubeinteraction.StateStarted),
			})
		if err != nil {
			return err
		}

		// sort the pipelinerun by creation time before adding to queue
		sortedPRs := sortPipelineRunsByCreationTimestamp(prs.Items)

		for _, pr := range sortedPRs {
			if !ownedBy(pr, &repo) {
				continue
			}
			order, exist := pr.GetAnnotations()[keys.ExecutionOrder]
			if !exist {
				// if the pipelineRun doesn't have an execution order annotation
				// then skip it, but keep initializing the remaining pipelineRuns
				// and repositories.
				continue
			}
			orderedList, err := FilterPipelineRunByState(ctx, tekton, strings.Split(order, ","), "", kubeinteraction.StateStarted)
			if err != nil {
				return err
			}

			_, err = qm.AddListToRunningQueue(&repo, orderedList)
			if err != nil {
				qm.logger.Error("failed to init queue for repo: ", repo.GetName())
			}
		}

		// now fetch all queued pipelineRun
		prs, err = tekton.TektonV1().PipelineRuns(repo.Namespace).
			List(ctx, v1.ListOptions{
				LabelSelector: fmt.Sprintf("%s,%s=%s", repoSelector, keys.State, kubeinteraction.StateQueued),
			})
		if err != nil {
			return err
		}

		// sort the pipelinerun by creation time before adding to queue
		sortedPRs = sortPipelineRunsByCreationTimestamp(prs.Items)

		for _, pr := range sortedPRs {
			if !ownedBy(pr, &repo) {
				continue
			}
			order, exist := pr.GetAnnotations()[keys.ExecutionOrder]
			if !exist {
				// if the pipelineRun doesn't have an execution order annotation
				// then skip it, but keep initializing the remaining pipelineRuns
				// and repositories.
				continue
			}
			orderedList, err := FilterPipelineRunByState(ctx, tekton, strings.Split(order, ","), tektonv1.PipelineRunSpecStatusPending, kubeinteraction.StateQueued)
			if err != nil {
				return err
			}
			if err := qm.AddToPendingQueue(&repo, orderedList); err != nil {
				qm.logger.Error("failed to init queue for repo: ", repo.GetName())
			}
		}
	}

	return nil
}

func (qm *Manager) RemoveRepository(repo *v1alpha1.Repository) {
	qm.lock.Lock()
	defer qm.lock.Unlock()

	repoKey := RepoKey(repo)
	delete(qm.queueMap, repoKey)
	delete(qm.admissions, repoKey)
	delete(qm.claims, repoKey)
}

func (qm *Manager) QueuedPipelineRuns(repo *v1alpha1.Repository) []string {
	qm.lock.Lock()
	defer qm.lock.Unlock()

	repoKey := RepoKey(repo)
	if sema, ok := qm.queueMap[repoKey]; ok {
		return sema.getCurrentPending()
	}
	return []string{}
}

func (qm *Manager) RunningPipelineRuns(repo *v1alpha1.Repository) []string {
	qm.lock.Lock()
	defer qm.lock.Unlock()

	repoKey := RepoKey(repo)
	if sema, ok := qm.queueMap[repoKey]; ok {
		return sema.getCurrentRunning()
	}
	return []string{}
}

func sortPipelineRunsByCreationTimestamp(prs []tektonv1.PipelineRun) []*tektonv1.PipelineRun {
	runTimeObj := make([]runtime.Object, len(prs))
	for i := range prs {
		runTimeObj[i] = &prs[i]
	}
	sort.ByField(creationTimestamp, runTimeObj)
	sortedPRs := make([]*tektonv1.PipelineRun, len(runTimeObj))
	for i, run := range runTimeObj {
		pr, _ := run.(*tektonv1.PipelineRun)
		sortedPRs[i] = pr
	}
	return sortedPRs
}
