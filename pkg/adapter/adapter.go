package adapter

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/v1alpha1"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/kubeinteraction"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params/info"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/params/versiondata"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/provider"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/provider/bitbucketcloud"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/provider/bitbucketdatacenter"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/provider/gitea"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/provider/github"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/provider/gitlab"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/tlsconfig"
	"github.com/openshift-pipelines/pipelines-as-code/pkg/tracing"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"knative.dev/eventing/pkg/adapter/v2"
	"knative.dev/pkg/logging"
	"knative.dev/pkg/system"
)

const globalAdapterPort = "8082"

// For incoming webhook requests and GitHub Apps with many installations the handler takes long
// e.g GitHub App with ~400 installations, it takes ~180s. For OpenShift deployments this also
// requires matching timeout on the pipelines-as-code-controller route (default is 30s).
const httpTimeoutHandler = 600 * time.Second

type envConfig struct {
	adapter.EnvConfig
}

func NewEnvConfig() adapter.EnvConfigAccessor {
	return &envConfig{
		adapter.EnvConfig{
			Namespace: system.Namespace(),
		},
	}
}

type listener struct {
	run    *params.Run
	kint   kubeinteraction.Interface
	logger *zap.SugaredLogger
}

type Response struct {
	Status  int    `json:"status"`
	Message string `json:"message"`
}

var _ adapter.Adapter = (*listener)(nil)

func New(run *params.Run, k *kubeinteraction.Interaction) adapter.AdapterConstructor {
	return func(ctx context.Context, _ adapter.EnvConfigAccessor, _ cloudevents.Client) adapter.Adapter {
		return &listener{
			logger: logging.FromContext(ctx),
			run:    run,
			kint:   k,
		}
	}
}

func (l *listener) Start(ctx context.Context) error {
	tp := tracing.New(l.logger)
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := tp.Shutdown(shutdownCtx); err != nil {
			l.logger.Errorw("failed to shut down tracer provider", "error", err)
		}
	}()

	adapterPort := globalAdapterPort
	envAdapterPort := os.Getenv("PAC_CONTROLLER_PORT")
	if envAdapterPort != "" {
		adapterPort = envAdapterPort
	}

	l.logger.Infof("Starting Pipelines as Code version: %s", strings.TrimSpace(versiondata.Version))
	mux := http.NewServeMux()

	// for handling probes
	mux.HandleFunc("/live", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "ok")
	})

	mux.HandleFunc("/", l.handleEvent(ctx))

	enabled, tlsCertFile, tlsKeyFile := l.isTLSEnabled()

	srv := &http.Server{
		Addr: ":" + adapterPort,
		Handler: http.TimeoutHandler(mux,
			httpTimeoutHandler, "Listener Timeout!\n"),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		IdleTimeout:       30 * time.Second,
	}

	if enabled {
		tlsConf := tlsconfig.LoadFromEnv(os.Getenv)
		serverTLSConfig, err := tlsConf.ToTLSConfig()
		if err != nil {
			// Do not fall back to a default TLS policy: that would silently drop
			// any other administrator restrictions. Refuse to start instead.
			return fmt.Errorf("invalid TLS configuration, refusing to start listener: %w", err)
		}
		l.logger.Infof("TLS Configuration: MinVersion=%s, CipherSuites=[%s], CurvePreferences=[%s]",
			tlsconfig.GetTLSVersionName(serverTLSConfig.MinVersion),
			tlsconfig.FormatCipherSuites(serverTLSConfig.CipherSuites),
			tlsconfig.FormatCurvePreferences(serverTLSConfig.CurvePreferences))

		cert, err := tls.LoadX509KeyPair(tlsCertFile, tlsKeyFile)
		if err != nil {
			return fmt.Errorf("failed to load TLS certificate: %w", err)
		}
		serverTLSConfig.Certificates = []tls.Certificate{cert}
		srv.TLSConfig = serverTLSConfig
	}

	// Start pac config syncer only once the listener configuration is valid
	go params.StartConfigSync(ctx, l.run)

	// Shut the server down gracefully when the context is cancelled
	// (SIGTERM/SIGINT via knative signals), so the process exits cleanly
	// instead of being killed at the end of the pod grace period.
	errCh := make(chan error, 1)
	go func() {
		var err error
		if enabled {
			err = srv.ListenAndServeTLS("", "")
		} else {
			err = srv.ListenAndServe()
		}
		errCh <- err
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
		l.logger.Info("shutting down listener")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

func (l listener) handleEvent(ctx context.Context) http.HandlerFunc {
	return func(response http.ResponseWriter, request *http.Request) {
		start := time.Now()
		eventID := getProviderEventIDFromHeader(request.Header)
		eventLogger := l.logger.With("event-id", eventID)
		defer func() {
			eventLogger.Infof("controller responded to event %s in %dms", eventID, time.Since(start).Milliseconds())
		}()
		if request.Method != http.MethodPost {
			l.writeResponse(response, http.StatusOK, "ok")
			return
		}

		// event body
		payload, err := io.ReadAll(request.Body)
		if err != nil {
			l.logger.Errorf("failed to read body : %v", err)
			response.WriteHeader(http.StatusInternalServerError)
			return
		}

		var eventBody map[string]any
		if string(payload) != "" {
			if err := json.Unmarshal(payload, &eventBody); err != nil {
				l.logger.Errorf("Invalid event body format format: %s", err)
				response.WriteHeader(http.StatusBadRequest)
				return
			}
		}

		var gitProvider provider.Interface
		var logger *zap.SugaredLogger

		event := info.NewEvent()
		pacInfo := l.run.Info.GetPacOpts()

		detected, configuring, err := github.ConfigureRepository(ctx, l.run, request, string(payload), &pacInfo, l.logger)
		if detected {
			if configuring && err == nil {
				l.writeResponse(response, http.StatusCreated, "configured")
				return
			}
			if configuring && err != nil {
				l.logger.Errorf("repository auto-configure has failed, err: %v", err)
				l.writeResponse(response, http.StatusOK, "failed to configure")
				return
			}
			l.writeResponse(response, http.StatusOK, "skipped event")
			return
		}

		isIncoming, targettedRepo, err := l.detectIncoming(ctx, event, request, payload)
		if err != nil {
			// detectIncoming returns errors only for /incoming requests.
			// Reject failed incoming requests without further event processing.
			l.logger.Errorf("error processing incoming webhook: %v", err)
			l.writeResponse(response, http.StatusBadRequest, "error processing incoming webhook: invalid request")
			return
		}

		if isIncoming {
			gitProvider, logger, err = l.processIncoming(event, targettedRepo)
		} else {
			gitProvider, logger, err = l.detectProvider(request, string(payload), &pacInfo)
		}

		// figure out which provider request coming from
		if err != nil || gitProvider == nil {
			l.writeResponse(response, http.StatusOK, err.Error())
			return
		}
		gitProvider.SetPacInfo(&pacInfo)

		tracedCtx := otel.GetTextMapPropagator().Extract(ctx, propagation.HeaderCarrier(request.Header))

		tracer := otel.Tracer(tracing.TracerName)
		tracedCtx, span := tracer.Start(
			tracedCtx, "PipelinesAsCode:ProcessEvent",
			trace.WithSpanKind(trace.SpanKindServer),
		)

		globalRepo, err := l.run.GetRepository(ctx, l.run.Info.Kube.Namespace, l.run.Info.Controller.GlobalRepository)
		if err == nil && globalRepo != nil {
			l.logger.Infof("detected global repository settings named %s in namespace %s", l.run.Info.Controller.GlobalRepository, l.run.Info.Kube.Namespace)
		} else {
			if err != nil {
				l.logger.Infof("global repository lookup failed: %v, continuing with empty global config", err)
			}
			globalRepo = &v1alpha1.Repository{}
		}

		s := sinker{
			run:        l.run,
			vcx:        gitProvider,
			kint:       l.kint,
			event:      event,
			logger:     logger,
			payload:    payload,
			pacInfo:    &pacInfo,
			globalRepo: globalRepo,
		}

		// clone the request to use it further
		localRequest := request.Clone(request.Context())

		go func() {
			eventHandlerStart := time.Now()
			defer func() {
				logger.Infof("event %s processed in %dms", eventID, time.Since(eventHandlerStart).Milliseconds())
				span.End()
			}()
			err := s.handleEvent(tracedCtx, localRequest)
			if err != nil {
				span.RecordError(err)
			}
		}()

		l.writeResponse(response, http.StatusAccepted, "accepted")
	}
}

func getProviderEventIDFromHeader(header http.Header) string {
	if header.Get("X-GitHub-Delivery") != "" {
		return header.Get("X-GitHub-Delivery")
	}
	// For Gitea/Forgejo
	if header.Get("X-Gitea-Delivery") != "" {
		return header.Get("X-Gitea-Delivery")
	}
	// For GitLab
	if header.Get("X-Gitlab-Event-UUID") != "" {
		return header.Get("X-Gitlab-Event-UUID")
	}
	// For Bitbucket cloud
	if header.Get("X-Request-UUID") != "" {
		return header.Get("X-Request-UUID")
	}
	// For Bitbucket data center
	if header.Get("X-Request-Id") != "" {
		return header.Get("X-Request-Id")
	}
	// return nil UUID to indicate that git provider is unknown
	return "00000000-0000-0000-0000-000000000000"
}

func (l listener) processRes(processEvent bool, provider provider.Interface, logger *zap.SugaredLogger, skipReason string, err error) (provider.Interface, *zap.SugaredLogger, error) {
	if processEvent {
		if provider == nil {
			return nil, logger, fmt.Errorf("internal error: no provider detected while processEvent is true")
		}
		provider.SetLogger(logger)
		return provider, logger, nil
	}
	if err != nil {
		errStr := fmt.Sprintf("got error while processing : %v", err)
		logger.Error(errStr)
		return nil, logger, fmt.Errorf("%s", errStr)
	}

	if skipReason != "" {
		logger.Debugf("skipping non supported event: %s", skipReason)
	}
	return nil, logger, fmt.Errorf("skipping non supported event")
}

func (l listener) detectProvider(req *http.Request, reqBody string, pacInfo *info.PacOpts) (provider.Interface, *zap.SugaredLogger, error) {
	log := *l.logger

	// payload validation
	var event map[string]any
	if err := json.Unmarshal([]byte(reqBody), &event); err != nil {
		return nil, &log, fmt.Errorf("invalid event body format: %w", err)
	}

	gitHub := github.New()
	gitHub.Run = l.run
	gitHub.SetPacInfo(pacInfo)
	isGH, processReq, logger, reason, err := gitHub.Detect(req, reqBody, &log)
	if isGH {
		return l.processRes(processReq, gitHub, logger, reason, err)
	}

	zegitea := &gitea.Provider{}
	isGitea, processReq, logger, reason, err := zegitea.Detect(req, reqBody, &log)
	if isGitea {
		return l.processRes(processReq, zegitea, logger, reason, err)
	}

	bitServer := &bitbucketdatacenter.Provider{}
	isBitServer, processReq, logger, reason, err := bitServer.Detect(req, reqBody, &log)
	if isBitServer {
		return l.processRes(processReq, bitServer, logger, reason, err)
	}

	gitLab := &gitlab.Provider{}
	isGitLab, processReq, logger, reason, err := gitLab.Detect(req, reqBody, &log)
	if isGitLab {
		return l.processRes(processReq, gitLab, logger, reason, err)
	}

	bitCloud := &bitbucketcloud.Provider{}

	isBitCloud, processReq, logger, reason, err := bitCloud.Detect(req, reqBody, &log)
	if isBitCloud {
		return l.processRes(processReq, bitCloud, logger, reason, err)
	}

	return l.processRes(false, nil, logger, "", fmt.Errorf("no supported Git provider has been detected"))
}

func (l listener) writeResponse(response http.ResponseWriter, statusCode int, message string) {
	response.WriteHeader(statusCode)
	response.Header().Set("Content-Type", "application/json")
	body := Response{
		Status:  statusCode,
		Message: message,
	}
	if err := json.NewEncoder(response).Encode(body); err != nil {
		l.logger.Errorf("failed to write back sink response: %v", err)
	}
}
