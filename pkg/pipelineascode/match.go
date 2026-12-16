package pipelineascode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	apipac "github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/keys"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/v1alpha1"
	pacerrors "github.com/openshift-pipelines/pipelines-as-code/pkg/errors"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/gitclient"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/matcher"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/opscomments"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params/info"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params/triggertype"
	prgroup "github.com/openshift-pipelines/pipelines-as-code/pkg/pipelinerungroup"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/provider"
	providerstatus "github.com/openshift-pipelines/pipelines-as-code/pkg/provider/status"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/resolve"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/secrets"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/templates"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	"go.uber.org/zap"
)

func (p *PacRun) matchRepoPR(ctx context.Context) ([]matcher.Match, map[string]*tektonv1.PipelineRun, *v1alpha1.Repository, error) {
	p.debugf("matchRepoPR: starting repo verification for url=%s", p.event.URL)
	repo, err := p.verifyRepoAndUser(ctx)
	if err != nil {
		return nil, nil, repo, err
	}
	if repo == nil {
		p.debugf("matchRepoPR: no repository match for url=%s", p.event.URL)
		return nil, nil, repo, nil
	}

	if p.noPipelineRuns {
		p.debugf("matchRepoPR: no pipelineruns in .tekton, skipping match")
		return nil, nil, repo, nil
	}

	if p.event.CancelPipelineRuns {
		p.debugf("matchRepoPR: cancel pipeline runs requested, skipping match")
		return nil, nil, repo, p.cancelPipelineRunsOpsComment(ctx, repo)
	}

	p.debugf("matchRepoPR: fetching pipelineruns from repo=%s/%s", repo.GetNamespace(), repo.GetName())
	matchedPRs, unmatchedPRs, err := p.getPipelineRunsFromRepo(ctx, repo)
	if err != nil {
		return nil, nil, repo, err
	}

	p.debugf("matchRepoPR: matched=%d repo=%s/%s", len(matchedPRs), repo.GetNamespace(), repo.GetName())
	return matchedPRs, unmatchedPRs, repo, nil
}

// verifyRepoAndUser verifies if the Repo CR exists for the Git Repository,
// if the user has permission to run CI  and also initialise provider client.
func (p *PacRun) verifyRepoAndUser(ctx context.Context) (*v1alpha1.Repository, error) {
	// Match the Event URL to a Repository URL,
	p.debugf("verifyRepoAndUser: matching repository for url=%s", p.event.URL)
	repo, err := matcher.MatchEventURLRepo(ctx, p.run, p.event, "")
	if err != nil {
		return nil, fmt.Errorf("error matching Repository for event: %w", err)
	}

	if repo == nil {
		msg := fmt.Sprintf("cannot find a repository match for %s", p.event.URL)
		p.eventEmitter.EmitMessage(nil, zap.WarnLevel, "RepositoryNamespaceMatch", msg)
		return nil, nil
	}
	p.debugf("verifyRepoAndUser: matched repo=%s/%s", repo.GetNamespace(), repo.GetName())

	p.logger = p.logger.With("namespace", repo.Namespace)
	p.vcx.SetLogger(p.logger)
	p.eventEmitter.SetLogger(p.logger)

	// Set up authenticated client with proper token scoping
	// NOTE: This is typically already done in sinker.processEvent() for all event types,
	// but we call it here as a safety net for edge cases (e.g., tests calling Run() directly,
	// or if the early setup in sinker failed/was skipped). The call is idempotent.
	// SetupAuthenticatedClient will merge global repo settings after determining secret namespace.
	err = gitclient.SetupAuthenticatedClient(ctx, p.vcx, p.k8int, p.run, p.event, repo, p.globalRepo, p.pacInfo, p.logger)
	if err != nil {
		return repo, err
	}
	p.debugf("verifyRepoAndUser: authenticated client setup complete")

	// Get the SHA commit info, we want to get the URL and commit title
	if p.event.SHA == "" || p.event.SHATitle == "" || p.event.SHAURL == "" {
		p.debugf("verifyRepoAndUser: fetching commit info")
		if err = p.vcx.GetCommitInfo(ctx, p.event); err != nil {
			return repo, fmt.Errorf("could not find commit info: %w", err)
		}
		p.debugf("verifyRepoAndUser: commit info loaded sha=%s title=%s", p.event.SHA, p.event.SHATitle)
	}

	// Verify whether the sender of the GitOps command (e.g., /test) has the appropriate permissions to
	// trigger CI on the repository, as any user is able to comment on a pushed commit in open-source repositories.
	if p.event.TriggerTarget == triggertype.Push && opscomments.IsAnyOpsEventType(p.event.EventType) {
		p.debugf("verifyRepoAndUser: checking access for gitops comment on push")
		status := providerstatus.StatusOpts{
			Status:       CompletedStatus,
			Title:        "Permission denied",
			Conclusion:   providerstatus.ConclusionFailure,
			DetailsURL:   p.event.URL,
			AccessDenied: true,
		}
		if allowed, err := p.checkAccessOrError(ctx, repo, status, "by GitOps comment on push commit"); !allowed {
			return nil, err
		}
	}

	// Check if the submitter is allowed to run this.
	// on push we don't need to check the policy since the user has pushed to the repo so it has access to it.
	// on comment we skip it for now, we are going to check later on
	if p.event.TriggerTarget != triggertype.Push && p.event.EventType != opscomments.NoOpsCommentEventType.String() {
		// Without any .tekton pipeline run there is nothing to approve: don't request
		// /ok-to-test nor create any check run, the event ends silently. A cancel
		// is not skipped: it still needs the access check before it cancels runs.
		if !p.event.CancelPipelineRuns && !p.hasPipelineRunTemplates(ctx, repo) {
			p.debugf("verifyRepoAndUser: no .tekton pipelineruns found, skipping access check")
			p.noPipelineRuns = true
			return repo, nil
		}
		p.debugf("verifyRepoAndUser: checking access for trigger target=%s event_type=%s", p.event.TriggerTarget, p.event.EventType)
		status := providerstatus.StatusOpts{
			Status:       queuedStatus,
			Title:        "Pending approval, waiting for an /ok-to-test",
			Conclusion:   providerstatus.ConclusionPending,
			DetailsURL:   p.event.URL,
			AccessDenied: true,
		}
		if allowed, err := p.checkAccessOrError(ctx, repo, status, "via "+p.event.TriggerTarget.String()); !allowed {
			return nil, err
		}
		// When /ok-to-test is approved, update the parent "Pipelines as Code CI" status to success
		// to indicate the approval was successful before pipelines start running.
		// we only do this for all providers except github apps since github apps use the checkRun API to update the status
		// checking installationID is <= 0 because sometime it's set to -1
		if p.event.EventType == opscomments.OkToTestCommentEventType.String() && p.event.InstallationID <= 0 {
			approvalStatus := providerstatus.StatusOpts{
				Status:     CompletedStatus,
				Title:      "Approved",
				Conclusion: providerstatus.ConclusionSuccess,
				DetailsURL: p.event.URL,
			}
			if err := p.vcx.CreateStatus(ctx, p.event, approvalStatus); err != nil {
				p.logger.Warnf("failed to update parent status on /ok-to-test approval: %v", err)
			}
		}
	}
	return repo, nil
}

// tektonDirFetch is the outcome of fetching the .tekton directory for an event.
type tektonDirFetch struct {
	templates string
	err       error
}

// fetchTektonDir returns the .tekton directory of the event. It asks the provider
// once per event, so the access check and the matching share the same result,
// including an empty one or an error.
func (p *PacRun) fetchTektonDir(ctx context.Context, repo *v1alpha1.Repository) (string, error) {
	if p.tektonDirFetched == nil {
		templates, err := p.vcx.GetTektonDir(ctx, p.event, tektonDir, pipelineRunProvenance(repo))
		p.tektonDirFetched = &tektonDirFetch{templates: templates, err: err}
	}
	return p.tektonDirFetched.templates, p.tektonDirFetched.err
}

// hasPipelineRunTemplates reports whether the .tekton directory holds a PipelineRun
// that could run. A missing directory, or one with only Tasks and Pipelines, has
// nothing to run. When it cannot be fetched or parsed it reports true, so the
// usual checks still run.
func (p *PacRun) hasPipelineRunTemplates(ctx context.Context, repo *v1alpha1.Repository) bool {
	rawTemplates, err := p.fetchTektonDir(ctx, repo)
	if err != nil {
		p.debugf("hasPipelineRunTemplates: GetTektonDir returned error: %v", err)
		return true
	}
	if rawTemplates == "" {
		return false
	}
	types, err := resolve.ReadTektonTypes(ctx, p.logger, rawTemplates)
	if err != nil {
		p.debugf("hasPipelineRunTemplates: ReadTektonTypes returned error: %v", err)
		return true
	}
	// a document that does not decode may be a broken PipelineRun: keep the
	// usual checks, so that it gets reported as before
	return len(types.PipelineRuns) > 0 || len(types.ValidationErrors) > 0
}

// pipelineRunProvenance returns where the .tekton directory is fetched from:
// the repository setting, "source" by default.
func pipelineRunProvenance(repo *v1alpha1.Repository) string {
	if repo.Spec.Settings != nil && repo.Spec.Settings.PipelineRunProvenance != "" {
		return repo.Spec.Settings.PipelineRunProvenance
	}
	return "source"
}

// getPipelineRunsFromRepo fetches pipelineruns from git repository and prepare them for creation.
func (p *PacRun) getPipelineRunsFromRepo(ctx context.Context, repo *v1alpha1.Repository) ([]matcher.Match, map[string]*tektonv1.PipelineRun, error) {
	provenance := pipelineRunProvenance(repo)
	repositoryRevision := getRepositoryRevisionForProvenance(p.event, provenance)
	p.debugf("getPipelineRunsFromRepo: repo=%s/%s provenance=%s", repo.GetNamespace(), repo.GetName(), provenance)
	rawTemplates, err := p.fetchTektonDir(ctx, repo)
	if err != nil && p.event.TriggerTarget == triggertype.PullRequest && strings.Contains(err.Error(), "error unmarshalling yaml file") {
		// make the error a bit more friendly for users who don't know what marshalling or intricacies of the yaml parser works
		// format is "error unmarshalling yaml file pr-bad-format.yaml: yaml: line 3: could not find expected ':'"
		// get the filename with a regexp
		reg := regexp.MustCompile(`error unmarshalling yaml file\s([^:]*):\s*(yaml:\s*)?(.*)`)
		matches := reg.FindStringSubmatch(err.Error())
		if len(matches) == 4 {
			p.reportValidationErrors(
				ctx, repo,
				[]*pacerrors.PacYamlValidations{
					{
						Name:   matches[1],
						Err:    fmt.Errorf("yaml validation error: %s", matches[3]),
						Schema: pacerrors.GenericBadYAMLValidation,
					},
				},
			)
			return nil, nil, nil
		}

		return nil, nil, err
	}

	if err != nil {
		p.debugf("getPipelineRunsFromRepo: GetTektonDir returned error: %v", err)
	} else {
		p.debugf("getPipelineRunsFromRepo: fetched templates length=%d", len(rawTemplates))
	}

	// This is for push event error logging because we can't create comment for yaml validation errors on push
	if err != nil || rawTemplates == "" {
		msg := ""
		reason := "RepositoryPipelineRunNotFound"
		logLevel := zap.InfoLevel
		if err != nil {
			reason = "RepositoryInvalidPipelineRunTemplate"
			logLevel = zap.ErrorLevel
			if strings.Contains(err.Error(), "error unmarshalling yaml file") {
				msg = "PipelineRun YAML validation"
			}
			msg += fmt.Sprintf(" err: %s", err.Error())
		} else {
			msg = fmt.Sprintf("cannot locate templates in %s/ directory for this repository in %s", tektonDir, p.event.HeadBranch)
		}
		p.eventEmitter.EmitMessage(nil, logLevel, reason, msg)
		return nil, nil, nil
	}

	// A follow-up is resolved again by the watcher at creation, when the
	// webhook payload is gone: template variables that only the payload can
	// expand are rejected here rather than left unreplaced in the created run.
	if p.pacInfo.EnableFollowUpRuns {
		if validations := validateFollowUpTemplates(rawTemplates); len(validations) > 0 {
			p.reportValidationErrors(ctx, repo, validations)
			return nil, nil, nil
		}
	}

	// check for condition if need update the pipelinerun with regexp from the
	// "raw" pipelinerun string
	if msg, needUpdate := p.checkNeedUpdate(rawTemplates); needUpdate {
		p.eventEmitter.EmitMessage(repo, zap.InfoLevel, "RepositoryNeedUpdate", msg)
		return nil, nil, fmt.Errorf("%s", msg)
	}

	// This is for bitbucket
	if p.event.CloneURL == "" {
		p.event.AccountID = ""
	}

	// NOTE(chmouel): Initially, matching is performed here to accurately
	// expand dynamic matching in events. This expansion is crucial for
	// applying dynamic variables, such as setting the `event_type` to
	// `on-comment` when matching a git provider's issue comment event with a
	// comment in an annotation. Although matching occurs three times within
	// this loop, which might seem inefficient, it's essential to maintain
	// current functionality without introducing potential errors or behavior
	// changes. Refactoring for optimization could lead to significant
	// challenges in tracking down issues. Despite the repetition, the
	// performance impact is minimal, involving only a loop and a few
	// conditions.
	if p.event.TargetTestPipelineRun == "" {
		rtypes, err := resolve.ReadTektonTypes(ctx, p.logger, rawTemplates)
		if err != nil {
			return nil, nil, err
		}
		p.debugf("getPipelineRunsFromRepo: pre-parse types: pipelineruns=%d pipelines=%d tasks=%d", len(rtypes.PipelineRuns), len(rtypes.Pipelines), len(rtypes.Tasks))
		// Don't fail or do anything if we don't have a match yet, we will do it properly later in this function
		_, _, _ = matcher.MatchPipelinerunByAnnotation(ctx, p.logger, rtypes.PipelineRuns, p.run, p.event, p.vcx, p.eventEmitter, repo, false)
	}
	// Replace those {{var}} placeholders user has in her template to the run.Info variable
	allTemplates := p.makeTemplate(ctx, repo, rawTemplates)
	templatedEvent := *p.event
	p.templatedEvent = &templatedEvent
	p.debugf("getPipelineRunsFromRepo: templated data length=%d", len(allTemplates))

	types, err := resolve.ReadTektonTypes(ctx, p.logger, allTemplates)
	if err != nil {
		return nil, nil, err
	}
	p.debugf("getPipelineRunsFromRepo: parsed types: pipelineruns=%d pipelines=%d tasks=%d validation_errors=%d", len(types.PipelineRuns), len(types.Pipelines), len(types.Tasks), len(types.ValidationErrors))

	if len(types.ValidationErrors) > 0 && p.event.TriggerTarget == triggertype.PullRequest {
		p.reportValidationErrors(ctx, repo, types.ValidationErrors)
	}
	pipelineRuns := types.PipelineRuns
	if len(pipelineRuns) == 0 {
		msg := fmt.Sprintf("cannot locate valid templates in %s/ directory for this repository in %s", tektonDir, p.event.HeadBranch)
		p.eventEmitter.EmitMessage(nil, zap.InfoLevel, "RepositoryCannotLocatePipelineRun", msg)
		return nil, nil, nil
	}
	p.debugf("getPipelineRunsFromRepo: pipelineRuns count=%d", len(pipelineRuns))
	pipelineRuns, err = resolve.MetadataResolve(pipelineRuns)
	if err != nil && len(pipelineRuns) == 0 {
		// Don't report errors for no-ops comment events to avoid a webhook feedback loop:
		// reporting creates a comment, which triggers another webhook, which hits the same error.
		if p.event.EventType == opscomments.NoOpsCommentEventType.String() {
			p.logger.Infof("skipping MetadataResolve error for no-ops comment event: %s", err)
			return nil, nil, nil
		}
		p.eventEmitter.EmitMessage(repo, zap.ErrorLevel, "FailedToResolvePipelineRunMetadata", err.Error())
		return nil, nil, err
	}
	p.debugf("getPipelineRunsFromRepo: metadata resolved for pipelineRuns count=%d", len(pipelineRuns))
	// every definition of the .tekton directory, before the remote task
	// resolution narrows the list down to the matched ones: the follow-up
	// graph is validated over all of them
	allDefinitions := pipelineRuns

	// Match the PipelineRun with annotation
	var matchedPRs []matcher.Match
	var unmatchedPRs map[string]*tektonv1.PipelineRun
	if p.event.TargetTestPipelineRun == "" {
		if matchedPRs, unmatchedPRs, err = matcher.MatchPipelinerunByAnnotation(ctx, p.logger, pipelineRuns, p.run, p.event, p.vcx, p.eventEmitter, repo, true); err != nil {
			prefix := provider.GetGitOpsCommentPrefix(repo)
			// Check if all pipelines have already succeeded - post comment so user gets feedback
			if errors.Is(err, matcher.NoFailedPipelineToRetestError(prefix)) {
				p.logger.Infof("RepositoryAllPipelinesSucceeded: %s", err.Error())
				p.eventEmitter.EmitMessage(nil, zap.InfoLevel, "RepositoryAllPipelinesSucceeded", err.Error())
				if commentErr := p.vcx.CreateComment(ctx, p.event, err.Error(), ""); commentErr != nil {
					return nil, nil, fmt.Errorf("error adding no pipelineruns to rerun comment: %w", commentErr)
				}
				return nil, unmatchedPRs, nil
			}
			// Don't fail when you don't have a match between pipeline and annotations
			p.eventEmitter.EmitMessage(nil, zap.WarnLevel, "RepositoryNoMatch", err.Error())
			// In a scenario where an external user submits a pull request and the repository owner uses the
			// GitOps command `/ok-to-test` to trigger CI, but no matching pull request is found,
			// a neutral check-run will be created on the pull request to indicate that no PipelineRun was triggered
			if p.event.EventType == opscomments.OkToTestCommentEventType.String() && len(matchedPRs) == 0 {
				text := fmt.Sprintf("No matching PipelineRun found for the '%s' event in .tekton/ directory. Please ensure that PipelineRun is configured for '%s' event.", p.event.TriggerTarget.String(), p.event.TriggerTarget.String())
				err = p.createNeutralStatus(ctx, "No PipelineRun matched", text)
				if err != nil {
					p.eventEmitter.EmitMessage(nil, zap.WarnLevel, "RepositoryCreateStatus", err.Error())
				}
				p.eventEmitter.EmitMessage(nil, zap.InfoLevel, "RepositoryNoMatch", text)
			}
			return nil, unmatchedPRs, nil
		}
		p.debugf("getPipelineRunsFromRepo: initial match count=%d", len(matchedPRs))
	}

	// if the event is a comment event, but we don't have any match from the keys.OnComment then do the ACL checks again
	// we skipped previously so we can get the match from the event to the pipelineruns
	if p.event.EventType == opscomments.NoOpsCommentEventType.String() || p.event.EventType == opscomments.OnCommentEventType.String() {
		status := providerstatus.StatusOpts{
			Status:       queuedStatus,
			Title:        "Pending approval, waiting for an /ok-to-test",
			Conclusion:   providerstatus.ConclusionPending,
			DetailsURL:   p.event.URL,
			AccessDenied: true,
		}
		if allowed, err := p.checkAccessOrError(ctx, repo, status, "by GitOps comment on push commit"); !allowed {
			return nil, nil, err
		}
	}

	// if event type is incoming then filter out the pipelineruns related to incoming event
	beforeIncomingFilter := pipelineRuns
	pipelineRuns = matcher.MatchRunningPipelineRunForIncomingWebhook(p.event.EventType, p.event.TargetPipelineRun, pipelineRuns)
	if pipelineRuns == nil {
		msg := fmt.Sprintf("cannot find pipelinerun %s for matching an incoming event in this repository", p.event.TargetPipelineRun)
		p.eventEmitter.EmitMessage(repo, zap.InfoLevel, "RepositoryCannotLocatePipelineRunForIncomingEvent", msg)
		return nil, nil, nil
	}
	p.debugf("getPipelineRunsFromRepo: incoming filter result count=%d", len(pipelineRuns))
	// An incoming webhook targeting a follow-up is rejected like a /test of
	// it: a follow-up only runs after its dependencies of the same event.
	if p.event.EventType == "incoming" && p.event.TargetPipelineRun != "" && len(pipelineRuns) == 1 {
		if deps, err := prgroup.DepsOf(pipelineRuns[0]); err != nil || len(deps) > 0 {
			msg := fmt.Sprintf("cannot run the pipelinerun %s from an incoming webhook: it is a follow-up (it has an %s annotation) and only runs after its dependencies of the same event",
				p.event.TargetPipelineRun, apipac.OnPipelineRun)
			p.eventEmitter.EmitMessage(repo, zap.InfoLevel, "RepositoryCannotRunFollowUpFromIncoming", msg)
			// a broken on-pipelinerun is still a follow-up: not an event error
			return nil, nil, nil //nolint:nilerr
		}
		// the follow-up definitions stay next to the target: they are never
		// started at event time, the planning keeps the ones following it
		for _, pr := range beforeIncomingFilter {
			if _, followUp := pr.GetAnnotations()[apipac.OnPipelineRun]; followUp && pr != pipelineRuns[0] {
				pipelineRuns = append(pipelineRuns, pr)
			}
		}
	}

	// if /test command is used then filter out the pipelinerun
	if p.event.TargetTestPipelineRun != "" {
		targetPR := filterRunningPipelineRunOnTargetTest(p.event.TargetTestPipelineRun, pipelineRuns)
		if targetPR == nil {
			msg := fmt.Sprintf("cannot find the targeted pipelinerun %s in this repository", p.event.TargetTestPipelineRun)
			p.eventEmitter.EmitMessage(repo, zap.InfoLevel, "RepositoryCannotLocatePipelineRun", msg)
			return nil, nil, nil
		}
		pipelineRuns = []*tektonv1.PipelineRun{targetPR}
		p.debugf("getPipelineRunsFromRepo: filtered to target pipelinerun=%s", p.event.TargetTestPipelineRun)
	}

	// finally resolve with fetching the remote tasks (if enabled)
	if p.pacInfo.RemoteTasks {
		// the follow-ups are not resolved at event time: the watcher resolves
		// them at creation, and a remote task only a follow-up references
		// must not fail the event of its dependencies
		var followUps []*tektonv1.PipelineRun
		// only resolve on the matched pipelineruns if we don't do explicit /test of unmatched pipelineruns
		if p.event.TargetTestPipelineRun == "" {
			types.PipelineRuns = nil
			for _, match := range matchedPRs {
				if match.Config[matcher.ConfigFollowUp] == "true" {
					followUps = append(followUps, match.PipelineRun)
					continue
				}
				for pr := range pipelineRuns {
					if match.PipelineRun.GetName() == "" && match.PipelineRun.GetGenerateName() == pipelineRuns[pr].GenerateName ||
						match.PipelineRun.GetName() != "" && match.PipelineRun.GetName() == pipelineRuns[pr].Name {
						types.PipelineRuns = append(types.PipelineRuns, pipelineRuns[pr])
					}
				}
			}
		}
		p.debugf("getPipelineRunsFromRepo: resolving remote tasks for pipelineRuns=%d", len(types.PipelineRuns))
		pipelineRuns, err = resolve.Resolve(ctx, p.run, p.logger, p.vcx, types, p.event, &resolve.Opts{
			GenerateName:       true,
			RemoteTasks:        true,
			RepositoryRevision: repositoryRevision,
		})
		if err != nil {
			p.eventEmitter.EmitMessage(repo, zap.ErrorLevel, "RepositoryFailedToMatch", fmt.Sprintf("failed to match pipelineRuns: %s", err.Error()))
			return nil, nil, err
		}
		pipelineRuns = append(pipelineRuns, followUps...)
	}

	err = p.changePipelineRun(ctx, repo, pipelineRuns)
	if err != nil {
		return nil, nil, err
	}
	p.debugf("getPipelineRunsFromRepo: updated pipelineRuns count=%d", len(pipelineRuns))
	// if we are doing explicit /test command then we only want to run the one that has matched the /test
	if p.event.TargetTestPipelineRun != "" {
		p.eventEmitter.EmitMessage(repo, zap.InfoLevel, "RepositoryMatchedPipelineRun", fmt.Sprintf("explicit testing via /test of PipelineRun %s", p.event.TargetTestPipelineRun))
		selectedPr := filterRunningPipelineRunOnTargetTest(p.event.TargetTestPipelineRun, pipelineRuns)
		if selectedPr == nil {
			msg := fmt.Sprintf("cannot find the targeted pipelinerun %s in this repository", p.event.TargetTestPipelineRun)
			p.eventEmitter.EmitMessage(repo, zap.InfoLevel, "RepositoryCannotLocatePipelineRun", msg)
			return nil, nil, nil
		}
		// A follow-up cannot be tested standalone: reject the /test.
		if deps, err := prgroup.DepsOf(selectedPr); err != nil || len(deps) > 0 {
			msg := fmt.Sprintf("cannot test the pipelinerun %s: it is a follow-up (it has an %s annotation) and only runs after its dependencies of the same event",
				p.event.TargetTestPipelineRun, apipac.OnPipelineRun)
			p.eventEmitter.EmitMessage(repo, zap.InfoLevel, "RepositoryCannotTestFollowUp", msg)
			if err := p.vcx.CreateComment(ctx, p.event, msg, ""); err != nil {
				p.eventEmitter.EmitMessage(repo, zap.ErrorLevel, "RepositoryCreateComment",
					fmt.Sprintf("cannot create comment on /test of follow-up %s: %s", p.event.TargetTestPipelineRun, err.Error()))
			}
			return nil, nil, nil
		}
		selectedRepo := p.resolveTargetNamespaceRepo(ctx, repo, selectedPr)
		if selectedRepo == nil {
			msg := fmt.Sprintf("skipping pipelinerun %s: target-namespace repo not found", pipelineRunIdentifier(selectedPr))
			p.eventEmitter.EmitMessage(repo, zap.InfoLevel, "RepositoryTargetNamespaceNotFound", msg)
			return nil, nil, nil
		}
		p.debugf("getPipelineRunsFromRepo: explicit /test using repo=%s/%s for pipelinerun=%s", selectedRepo.GetNamespace(), selectedRepo.GetName(), pipelineRunIdentifier(selectedPr))
		return []matcher.Match{{
			PipelineRun: selectedPr,
			Repo:        selectedRepo,
		}}, nil, nil
	}

	// unmatchedPRs are filtered out above if RemoteTasks is enabled so we should also check if RemoteTasks is enabled then
	// return unmatchedPRs from last call to MatchPipelinerunByAnnotation and if RemoteTasks is disabled then return unmatchedPRs from here
	matchedPRs, unmatchedPRsNew, err := matcher.MatchPipelinerunByAnnotation(ctx, p.logger, pipelineRuns, p.run, p.event, p.vcx, p.eventEmitter, repo, false)
	if !p.pacInfo.RemoteTasks {
		unmatchedPRs = unmatchedPRsNew
	}
	if err != nil {
		// Don't fail when you don't have a match between pipeline and annotations
		p.eventEmitter.EmitMessage(nil, zap.WarnLevel, "RepositoryNoMatch", err.Error())
		return nil, unmatchedPRs, nil
	}
	p.debugf("getPipelineRunsFromRepo: final match count=%d", len(matchedPRs))

	// plan the follow-ups last: the plan needs the matched definitions and
	// every other definition of the .tekton directory. A /retest drops the
	// already-succeeded templates from both the matched and the unmatched
	// lists, and a follow-up waiting on one must not be taken for a missing
	// dependency.
	matchedPRs = p.planFollowUps(ctx, repo, matchedPRs, unmatchedPRs, allDefinitions)
	p.debugf("getPipelineRunsFromRepo: count after follow-up planning=%d", len(matchedPRs))

	return matchedPRs, unmatchedPRs, nil
}

func getRepositoryRevisionForProvenance(event *info.Event, provenance string) string {
	// Preserve existing provider behavior unless the event requires pinned repository resolution.
	if event.PipelineRunSourceRevision == "" {
		return ""
	}
	if provenance == "default_branch" {
		return event.DefaultBranch
	}
	return event.PipelineRunSourceRevision
}

func filterRunningPipelineRunOnTargetTest(testPipeline string, prs []*tektonv1.PipelineRun) *tektonv1.PipelineRun {
	for _, pr := range prs {
		if prName, ok := pr.GetAnnotations()[apipac.OriginalPRName]; ok {
			if prName == testPipeline {
				return pr
			}
		}
	}
	return nil
}

func pipelineRunIdentifier(pr *tektonv1.PipelineRun) string {
	if pr == nil {
		return "<nil>"
	}
	if pr.GetName() != "" {
		return pr.GetName()
	}
	if pr.GetGenerateName() != "" {
		return pr.GetGenerateName()
	}
	return "<unnamed>"
}

func (p *PacRun) resolveTargetNamespaceRepo(ctx context.Context, fallbackRepo *v1alpha1.Repository, pr *tektonv1.PipelineRun) *v1alpha1.Repository {
	if fallbackRepo == nil || pr == nil {
		return fallbackRepo
	}

	targetNS, ok := pr.GetAnnotations()[apipac.TargetNamespace]
	if !ok || targetNS == "" {
		return fallbackRepo
	}
	if targetNS == fallbackRepo.GetNamespace() {
		return fallbackRepo
	}

	targetRepo, err := matcher.MatchEventURLRepo(ctx, p.run, p.event, targetNS)
	if err != nil {
		p.logger.Warnf("resolveTargetNamespaceRepo: failed to lookup target namespace=%s for pipelinerun=%s: %v", targetNS, pipelineRunIdentifier(pr), err)
		return nil
	}
	if targetRepo == nil {
		p.logger.Warnf("resolveTargetNamespaceRepo: no repository found in target namespace=%s for pipelinerun=%s", targetNS, pipelineRunIdentifier(pr))
		return nil
	}

	p.debugf("resolveTargetNamespaceRepo: resolved pipelinerun=%s to repo=%s/%s via target-namespace=%s", pipelineRunIdentifier(pr), targetRepo.GetNamespace(), targetRepo.GetName(), targetNS)
	return targetRepo
}

// changePipelineRun go over each pipelineruns and modify things into it.
//
// - the secret template variable with a random one as generated from GetBasicAuthSecretName
// - the template variable with the one from the event (this includes the remote pipeline that has template variables).
func (p *PacRun) changePipelineRun(ctx context.Context, repo *v1alpha1.Repository, prs []*tektonv1.PipelineRun) error {
	p.debugf("changePipelineRun: processing %d pipelineruns", len(prs))
	for k, pr := range prs {
		prName := pr.GetName()
		if prName == "" {
			prName = pr.GetGenerateName()
		}
		p.debugf("changePipelineRun: processing pipelinerun=%s", prName)

		np, err := withGitAuthSecret(pr, prName, func(s string) string { return p.makeTemplate(ctx, repo, s) })
		if err != nil {
			return err
		}
		prs[k] = np
		p.debugf("changePipelineRun: updated pipelinerun=%s with git_auth_secret annotation", prName)
	}
	return nil
}

// withGitAuthSecret returns a copy of the PipelineRun with a freshly generated
// git auth secret name: the {{ git_auth_secret }} placeholder expanded, the
// remaining template variables expanded by template, and the annotation set.
func withGitAuthSecret(pr *tektonv1.PipelineRun, prName string, template func(string) string) (*tektonv1.PipelineRun, error) {
	b, err := json.Marshal(pr)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal PipelineRun %s: %w", prName, err)
	}

	name := secrets.GenerateBasicAuthSecretName()
	processed := templates.ReplacePlaceHoldersVariables(string(b), map[string]string{
		"git_auth_secret": name,
	}, nil, nil, map[string]any{})
	processed = template(processed)

	var np *tektonv1.PipelineRun
	if err := json.Unmarshal([]byte(processed), &np); err != nil {
		return nil, fmt.Errorf("failed to unmarshal PipelineRun %s: %w", prName, err)
	}
	// don't crash when we don't have any annotations
	if np.Annotations == nil {
		np.Annotations = map[string]string{}
	}
	np.Annotations[apipac.GitAuthSecret] = name
	return np, nil
}

// checkNeedUpdate checks if the template needs an update form the user, try to
// match some patterns for some issues in a template to let the user know they need to
// update.
//
// We otherwise fail with a descriptive error message to the user (check run
// interface on as comment for other providers) on how to update.
//
// Checks are deprecated/removed to n+2 release of OSP.
func (p *PacRun) checkNeedUpdate(_ string) (string, bool) {
	return "", false
}

func (p *PacRun) createNeutralStatus(ctx context.Context, title, text string) error {
	p.debugf("createNeutralStatus: title=%s", title)
	status := providerstatus.StatusOpts{
		Status:     CompletedStatus,
		Title:      title,
		Text:       text,
		Conclusion: providerstatus.ConclusionNeutral,
		DetailsURL: p.event.URL,
	}
	if err := p.vcx.CreateStatus(ctx, p.event, status); err != nil {
		return fmt.Errorf("failed to run create status, user is not allowed to run the CI:: %w", err)
	}

	return nil
}
