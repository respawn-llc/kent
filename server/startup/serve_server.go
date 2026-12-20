package startup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"core/server/authmanager"
	"core/server/authservice"
	serverbootstrap "core/server/bootstrap"
	"core/server/capabilityfacts"
	"core/server/chatcontext"
	"core/server/commandenv"
	"core/server/core"
	"core/server/onboardingservice"
	"core/server/serverstatus"
	"core/server/transport"
	"core/shared/apicontract"
	"core/shared/config"
	onboardingpb "core/shared/protoapi/gen/kent/api/onboarding"
	serverpb "core/shared/protoapi/gen/kent/api/server"
	"core/shared/protocol"
	"core/shared/proxyhttp"
	"core/shared/serverapi"

	"google.golang.org/protobuf/types/known/emptypb"
)

type ServeServer struct {
	*core.Core
	deps         *startupGatewayDependencies
	cancelSignIn context.CancelFunc
}

var localSocketListener = listenLocalSocket

func loadLeasedConfig(req *serverbootstrap.Request, root string, origin config.Origin) (config.App, error) {
	req.LoadOptions.ConfigRoot = root
	resolved, err := serverbootstrap.ResolveConfig(*req)
	if err != nil {
		panicOnMetadataMigrationFailure(err)
		return config.App{}, err
	}
	resolved.Config.Source.Sources["persistence_root"] = origin
	return resolved.Config, nil
}

func StartServeServer(ctx context.Context, req Request) (*ServeServer, error) {
	bootstrapReq := buildRequest(req)
	root, origin, err := config.ResolvePersistenceRootWithOrigin(bootstrapReq.LoadOptions.ConfigRoot)
	if err != nil {
		return nil, err
	}
	root, err = config.PreparePersistenceRoot(root)
	if err != nil {
		return nil, err
	}
	rootLease, err := core.AcquireRootLock(root)
	if err != nil {
		return nil, err
	}
	transferred := false
	defer func() {
		if !transferred {
			_ = rootLease.Close()
		}
	}()
	var serviceEnvironment *commandenv.ServiceEnvironment
	if req.UserService {
		resolver, err := commandenv.NewResolver(os.Environ())
		if err != nil {
			return nil, fmt.Errorf("capture the server account developer environment: %w", err)
		}
		captured, captureErr := resolver.Capture(ctx)
		serviceEnvironment, err = serviceEnvironmentAfterCapture(resolver, captured, captureErr)
		if err != nil {
			return nil, err
		}
	}
	if err := serverbootstrap.ConvertProviderConfiguration(ctx, root); err != nil {
		return nil, err
	}
	environment, err := serverbootstrap.LoadEnvironment(root)
	if err != nil {
		return nil, err
	}
	proxy, err := config.ResolveServerProxy(root, environment.FileLookup)
	if err != nil {
		return nil, err
	}
	if err := proxyhttp.Configure(proxy); err != nil {
		return nil, err
	}
	cfg, err := loadLeasedConfig(&bootstrapReq, root, origin)
	if err != nil {
		return nil, err
	}
	store := auth.NewFileStore(config.GlobalAuthConfigPath(cfg))
	signInCtx, cancelSignIn := context.WithCancel(ctx)
	defer func() {
		if !transferred {
			cancelSignIn()
		}
	}()
	authSupport, err := serverbootstrap.BuildAuthSupport(signInCtx, root, store, environment.Lookup, config.Loaders{})
	if err != nil {
		return nil, err
	}
	if cfg.Source.SettingsFileExists() {
		appCore, err := startCore(ctx, cfg, authSupport, coreOptionsForBootstrap(bootstrapReq, rootLease, serviceEnvironment))
		if err != nil {
			return nil, err
		}
		transferred = true
		return &ServeServer{Core: appCore, cancelSignIn: cancelSignIn}, nil
	}
	finalizer, err := onboarding.NewFinalizer(onboarding.Options{
		Baseline:        cfg.Settings,
		BaselineSources: cfg.Source.Sources,
		PersistenceRoot: cfg.PersistenceRoot,
		WorkspaceRoot:   cfg.WorkspaceRoot,
		SettingsPath:    cfg.Source.File(config.FileGlobal).Path,
		Connections:     authSupport.Connections(),
	})
	if err != nil {
		return nil, err
	}
	deps := newStartupGatewayDependencies(ctx, cfg, bootstrapReq, authSupport, rootLease, finalizer, serviceEnvironment)
	transferred = true
	return &ServeServer{deps: deps, cancelSignIn: cancelSignIn}, nil
}

func (s *ServeServer) Serve(ctx context.Context) error {
	if ctx == nil {
		return errContextRequired
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil {
		return errors.New("server is required")
	}
	rpc, err := s.startRPC()
	if err != nil {
		s.stopSignIn()
		return err
	}
	defer s.close()
	select {
	case <-ctx.Done():
		s.stopSignIn()
		rpc.shutdown()
		rpc.wait()
		return ctx.Err()
	case serveErr := <-rpc.errCh:
		s.stopSignIn()
		rpc.shutdown()
		rpc.waitRemaining()
		return serveErr
	}
}

func (s *ServeServer) Close() error {
	if s == nil {
		return nil
	}
	s.stopSignIn()
	if s.Core != nil {
		return s.Core.Close()
	}
	if s.deps != nil {
		return s.deps.Close()
	}
	return nil
}

func (s *ServeServer) stopSignIn() {
	if s.cancelSignIn != nil {
		s.cancelSignIn()
	}
}

func (s *ServeServer) close() {
	if s == nil || s.deps == nil {
		return
	}
	_ = s.deps.Close()
}

// runningRPC tracks the HTTP servers exposing a Core's control endpoints over
// the bound loopback listeners so they can be shut down together.
type runningRPC struct {
	gateway     *transport.Gateway
	httpServers []*http.Server
	errCh       chan error
	count       int
}

func (r *runningRPC) shutdown() {
	r.gateway.Close()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, httpServer := range r.httpServers {
		_ = httpServer.Shutdown(shutdownCtx)
	}
}

func (r *runningRPC) wait() {
	for i := 0; i < r.count; i++ {
		<-r.errCh
	}
}

func (r *runningRPC) waitRemaining() {
	for i := 0; i < r.count-1; i++ {
		<-r.errCh
	}
}

func (s *ServeServer) listenConfig() config.App {
	if s.Core != nil {
		return s.Core.Config()
	}
	return s.deps.snapshot.Load().cfg
}

func (s *ServeServer) startRPC() (*runningRPC, error) {
	if s.Core == nil && s.deps == nil {
		return nil, errors.New("startup dependencies are required")
	}
	listenCfg := s.listenConfig()
	identity := newServerIdentity(listenCfg)
	var gateway *transport.Gateway
	var status apicontract.ServerStatusService
	var err error
	if s.Core != nil {
		gateway, err = transport.NewGateway(s.Core, identity)
		status = s.Core.ServerStatusClient()
	} else {
		gateway, err = transport.NewStartupGateway(s.deps, identity)
		status = s.deps
	}
	if err != nil {
		return nil, err
	}
	listenAddress := net.JoinHostPort(listenCfg.Settings.ServerHost, strconv.Itoa(listenCfg.Settings.ServerPort))
	tcpListener, err := net.Listen("tcp", listenAddress)
	if err != nil {
		gateway.Close()
		return nil, fmt.Errorf("listen local control endpoint: %w", err)
	}
	listeners := []net.Listener{tcpListener}
	if localListener, ok, localErr := localSocketListener(listenCfg); localErr != nil {
		// Derived same-machine UDS is additive only. Configured TCP stays authoritative.
	} else if ok {
		listeners = append(listeners, localListener)
	}
	mux := buildServerMux(status, identity, gateway)
	httpServers := make([]*http.Server, 0, len(listeners))
	errCh := make(chan error, len(listeners))
	for _, listener := range listeners {
		httpServer := &http.Server{Handler: mux}
		httpServers = append(httpServers, httpServer)
		go func(server *http.Server, frontend net.Listener) {
			serveErr := server.Serve(frontend)
			if serveErr == nil || errors.Is(serveErr, http.ErrServerClosed) {
				errCh <- nil
				return
			}
			errCh <- serveErr
		}(httpServer, listener)
	}
	return &runningRPC{gateway: gateway, httpServers: httpServers, errCh: errCh, count: len(listeners)}, nil
}

// newServerIdentity builds the protocol identity stamped on every handshake. The
// PersistenceRootID lets clients confirm an attached server actually serves the
// requested root (see config.PersistenceRootHash and the root-aware attach path).
func newServerIdentity(cfg config.App) protocol.ServerIdentity {
	return protocol.ServerIdentity{
		ProtocolVersion:   protocol.Version,
		ServerID:          fmt.Sprintf(config.Command+":%d", os.Getpid()),
		PID:               os.Getpid(),
		PersistenceRootID: config.PersistenceRootHash(cfg.PersistenceRoot),
	}
}

func buildServerMux(statusClient apicontract.ServerStatusService, identity protocol.ServerIdentity, gateway *transport.Gateway) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc(protocol.HealthPath, func(w http.ResponseWriter, r *http.Request) {
		writeStatusJSON(w, http.StatusOK, map[string]any{
			"status":    protocol.HealthStatusOK,
			"server_id": identity.ServerID,
			"pid":       identity.PID,
		})
	})
	mux.HandleFunc(protocol.ReadinessPath, func(w http.ResponseWriter, r *http.Request) {
		if statusClient == nil {
			writeStatusJSON(w, http.StatusServiceUnavailable, map[string]any{
				"ready":           false,
				"transport_ready": true,
				"server_id":       identity.ServerID,
				"pid":             identity.PID,
			})
			return
		}
		response, _ := statusClient.GetReadiness(r.Context(), &emptypb.Empty{})
		readiness := &serverpb.Readiness{}
		if response != nil && response.Readiness != nil {
			readiness = response.Readiness
		}
		status := http.StatusServiceUnavailable
		body := map[string]any{
			"ready":     readiness.Ready,
			"server_id": identity.ServerID,
			"pid":       identity.PID,
		}
		if readiness.Ready {
			status = http.StatusOK
		} else {
			body["transport_ready"] = true
		}
		if !readiness.Ready && len(readiness.Causes) > 0 {
			cause := readiness.Causes[0]
			body["reason"] = cause.Code
			if cause.DiagnosticId != nil {
				body["diagnostic"] = *cause.DiagnosticId
			}
		}
		writeStatusJSON(w, status, body)
	})
	mux.Handle(protocol.RPCPath, gateway.Handler())
	mux.Handle(transport.ViewedImageBodyPath, gateway.ViewedImageHandler())
	mux.Handle(transport.SpeechUploadPath, gateway.SpeechHandler())
	return mux
}

func writeStatusJSON(w http.ResponseWriter, status int, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

type startupGatewayDependencies struct {
	mu                 sync.Mutex
	bootstrap          serverbootstrap.Request
	authSupport        serverbootstrap.AuthSupport
	rootLease          *core.RootLockLease
	serviceEnvironment *commandenv.ServiceEnvironment
	finalizer          apicontract.OnboardingFinalizeService
	snapshot           atomic.Pointer[startupDependencySnapshot]
}

type startupDependencySnapshot struct {
	cfg        config.App
	core       *core.Core
	activation *serverapi.ServerNotReadyError
}

func newStartupGatewayDependencies(ctx context.Context, cfg config.App, bootstrapReq serverbootstrap.Request, authSupport serverbootstrap.AuthSupport, rootLease *core.RootLockLease, finalizer *onboarding.Finalizer, serviceEnvironment *commandenv.ServiceEnvironment) *startupGatewayDependencies {
	if ctx == nil {
		ctx = context.Background()
	}
	deps := &startupGatewayDependencies{bootstrap: bootstrapReq, authSupport: authSupport, rootLease: rootLease, serviceEnvironment: serviceEnvironment}
	deps.snapshot.Store(&startupDependencySnapshot{cfg: cfg})
	deps.finalizer = startupFinalizeService{service: finalizer, activate: deps.activate, activationContext: ctx}
	return deps
}

func (d *startupGatewayDependencies) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	snapshot := d.snapshot.Load()
	if snapshot.core != nil {
		d.snapshot.Store(&startupDependencySnapshot{cfg: snapshot.cfg})
		return snapshot.core.Close()
	}
	if d.rootLease != nil {
		err := d.rootLease.Close()
		d.rootLease = nil
		return err
	}
	return nil
}

func (d *startupGatewayDependencies) activate(ctx context.Context, resp *onboardingpb.FinalizeSuccess) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.snapshot.Load().core != nil {
		return nil
	}
	refreshed, err := serverbootstrap.ResolveConfig(d.bootstrap)
	if err != nil {
		panicOnMetadataMigrationFailure(err)
		return d.activationError(resp, err)
	}
	// Pin the original root across setup while preserving its reported source.
	refreshed.Config.Source.Sources["persistence_root"] = d.snapshot.Load().cfg.Source.Sources["persistence_root"]
	appCore, err := startCore(
		ctx,
		refreshed.Config,
		d.authSupport,
		coreOptionsForBootstrap(d.bootstrap, d.rootLease, d.serviceEnvironment),
	)
	if err != nil {
		return d.activationError(resp, err)
	}
	d.rootLease = nil
	d.snapshot.Store(&startupDependencySnapshot{cfg: refreshed.Config, core: appCore})
	return nil
}

func serviceEnvironmentAfterCapture(
	resolver *commandenv.Resolver,
	captured commandenv.Environment,
	captureErr error,
) (*commandenv.ServiceEnvironment, error) {
	if captureErr != nil {
		return nil, fmt.Errorf("capture the server account developer environment; correct the account's shell configuration and restart the service: %w", captureErr)
	}
	serviceEnvironment, err := commandenv.NewServiceEnvironment(resolver, captured)
	if err != nil {
		return nil, fmt.Errorf("prepare the server account developer environment: %w", err)
	}
	return &serviceEnvironment, nil
}

func (d *startupGatewayDependencies) activationError(resp *onboardingpb.FinalizeSuccess, err error) error {
	snapshot := d.snapshot.Load()
	settingsPath := resp.GetSettingsPath()
	diagnostic := err.Error()
	failure := &serverapi.ServerNotReadyError{Details: &serverpb.ServerNotReadyDetails{
		Reason:              serverpb.ServerNotReadyReason_SERVER_NOT_READY_REASON_ACTIVATION_FAILED,
		OnboardingCompleted: true,
		SettingsPath:        &settingsPath,
		Diagnostic:          &diagnostic,
	}, Cause: err}
	d.snapshot.Store(&startupDependencySnapshot{cfg: snapshot.cfg, activation: failure})
	return failure
}

func (snapshot *startupDependencySnapshot) unavailable() *serverapi.ServerNotReadyError {
	if snapshot.activation != nil {
		return snapshot.activation
	}
	return serverapi.OnboardingRequired()
}

func (d *startupGatewayDependencies) ActiveCore() (transport.GatewayDependencies, error) {
	snapshot := d.snapshot.Load()
	if snapshot.core == nil {
		return nil, snapshot.unavailable()
	}
	return snapshot.core, nil
}

func (d *startupGatewayDependencies) GetReadiness(ctx context.Context, req *emptypb.Empty) (*serverpb.GetReadinessSuccess, error) {
	snapshot := d.snapshot.Load()
	if snapshot.core != nil {
		return snapshot.core.ServerStatusClient().GetReadiness(ctx, req)
	}
	resp, err := serverstatus.NewServerStatusService(snapshot.cfg, nil).GetReadiness(ctx, req)
	if err != nil {
		return nil, err
	}
	reason := snapshot.unavailable().Code()
	diagnosticID := reason
	if snapshot.activation != nil {
		diagnosticID += ":" + snapshot.activation.Unwrap().Error()
	}
	resp.Readiness.Ready = false
	resp.Readiness.Causes = []*serverpb.ReadinessCause{{
		Code: reason, Severity: serverpb.ReadinessSeverity_READINESS_SEVERITY_ERROR, DiagnosticId: &diagnosticID,
	}}
	return resp, nil
}

func (d *startupGatewayDependencies) GetUpdateStatus(ctx context.Context, req *emptypb.Empty) (*serverpb.GetUpdateStatusSuccess, error) {
	snapshot := d.snapshot.Load()
	if snapshot.core == nil {
		return &serverpb.GetUpdateStatusSuccess{Status: &serverpb.UpdateStatus{
			Status: &serverpb.UpdateStatus_CheckUnavailable{CheckUnavailable: &emptypb.Empty{}},
		}}, nil
	}
	return snapshot.core.ServerStatusClient().GetUpdateStatus(ctx, req)
}

type startupFinalizeService struct {
	service           apicontract.OnboardingFinalizeService
	activate          func(context.Context, *onboardingpb.FinalizeSuccess) error
	activationContext context.Context
}

func (s startupFinalizeService) Finalize(ctx context.Context, req *onboardingpb.FinalizeRequest) (*onboardingpb.FinalizeSuccess, error) {
	resp, err := s.service.Finalize(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := s.activate(s.activationContext, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

func (d *startupGatewayDependencies) AuthBootstrapClient() apicontract.AuthBootstrapService {
	return d.authSupport.Connections()
}
func (d *startupGatewayDependencies) ConnectionManagementClient() apicontract.ConnectionManagementService {
	return d.authSupport.Connections()
}
func (d *startupGatewayDependencies) AuthStatusClient() apicontract.AuthStatusService {
	if c := d.snapshot.Load().core; c != nil {
		return c.AuthStatusClient()
	}
	return authservice.NewStatusService(d.authSupport.ConnectionResolver(), nil)
}
func (d *startupGatewayDependencies) CapabilityFactsClient() apicontract.CapabilityFactsService {
	snapshot := d.snapshot.Load()
	if snapshot.core != nil {
		return snapshot.core.CapabilityFactsClient()
	}
	return capabilityfacts.NewService(capabilityfacts.Options{Config: snapshot.cfg, Setup: d.authSupport.Connections()})
}
func (d *startupGatewayDependencies) ServerStatusClient() apicontract.ServerStatusService { return d }
func (d *startupGatewayDependencies) OnboardingFinalizeClient() apicontract.OnboardingFinalizeService {
	return d.finalizer
}
