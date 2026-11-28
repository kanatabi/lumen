package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/kanatabi/lumen/internal/adminsvc"
	"github.com/kanatabi/lumen/internal/api"
	"github.com/kanatabi/lumen/internal/api/admin"
	"github.com/kanatabi/lumen/internal/api/public"
	"github.com/kanatabi/lumen/internal/authz"
	"github.com/kanatabi/lumen/internal/bao"
	"github.com/kanatabi/lumen/internal/config"
	"github.com/kanatabi/lumen/internal/finance"
	"github.com/kanatabi/lumen/internal/identity"
	"github.com/kanatabi/lumen/internal/media"
	"github.com/kanatabi/lumen/internal/notifications"
	"github.com/kanatabi/lumen/internal/obs"
	"github.com/kanatabi/lumen/internal/role"
	"github.com/kanatabi/lumen/internal/service"
	"github.com/kanatabi/lumen/internal/tasks"
	"github.com/kanatabi/lumen/internal/throttle"
)

// serverCommand: the HTTP process, surfaces classified by LUMEN_ROLE —
// admin = the §8 control plane only; cms = §1 + the content desks;
// unset/all = everything (the legacy dev plane, today's behavior).
func serverCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "server",
		Short: "serve HTTP surfaces for LUMEN_ROLE (admin | cms | all=legacy dev)",
		RunE:  func(*cobra.Command, []string) error { return runServer() },
	}
}

func runServer() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	deps, err := initDependencies(ctx)
	if err != nil {
		return err
	}
	defer deps.Close()
	if err := deps.config.ValidateServer(); err != nil {
		return err
	}
	srv := startHTTP(deps)
	metricsSrv := startMetrics(deps)

	// Wait for shutdown signal
	<-ctx.Done()
	log.Print("server: shutdown signal — draining")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("server: shutdown: %v", err)
	}
	if err := metricsSrv.Shutdown(shutdownCtx); err != nil {
		log.Printf("metrics: shutdown: %v", err)
	}

	return nil
}

// startHTTP is the reusable HTTP lifecycle primitive (runAll composes it
// with the worker's) — build, attach, listen in background; caller Shutdowns.
// The COMPOSITION ROOT is where the role becomes concrete: which services
// exist, which mounts they get, and what honest absence looks like.
func startHTTP(deps *dependencies) *http.Server {
	cfg := deps.config
	planes := cfg.Role.Planes()

	pub := public.New(service.New(deps.store, deps.engineForService()), deps.engine)
	pub.EnableDBReadiness(deps.ping)

	var adm *admin.Handler
	switch cfg.Role {
	case role.Admin:
		adm = buildControlPlane(deps)
	case role.CMS:
		adm = buildContentPlane(deps)
	default: // role.All — the legacy dev plane: every surface, local auth
		adm = buildAllPlane(deps)
	}

	handler := api.NewRouter(pub, adm, planes)
	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		log.Printf("server: HTTP listening on %s (role=%s)", srv.Addr, cfg.Role)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http: %v", err)
		}
	}()
	return srv
}

// startMetrics is the UNROUTED observability listener (LUMEN_METRICS_PORT,
// default 9090): /metrics only — Traefik never routes it, the pod's
// prometheus.io/* annotations opt the scrape in (the no-sidecar contract).
// EVERY process carries it: the server's inbound RED, the worker's job
// counters — a queue worker without /metrics is a blind spot.
func startMetrics(deps *dependencies) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("/metrics", obs.Handler())
	srv := &http.Server{
		Addr:              ":" + deps.config.MetricsPort,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		log.Printf("metrics: listening on %s (unrouted; scrape opt-in via pod annotations)", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("metrics: %v", err)
		}
	}()
	return srv
}

// buildControlPlane wires lumen-admin: the mint, the wizard, verify,
// users, the §9 relay. NO content routes, NO queue, NO engine — its
// database does not contain those tables, so a stray mount would answer
// 500s, which is exactly what honest absence prevents.
func buildControlPlane(deps *dependencies) *admin.Handler {
	cfg := deps.config
	svc := adminsvc.New(deps.store, nil, nil, cfg.SessionSecret, throttle.New(0))
	if bao.Enabled() {
		baoClient, err := bao.New()
		if err != nil {
			log.Fatalf("bao client: %v", err)
		}
		svc.EnableBao(baoClient)
		log.Print("secrets plane: configured (§9 relay live — admin plane)")
	} else {
		log.Print("secrets plane: not configured — /admin/bao absent (honest, §9)")
	}
	if cfg.WebAuthnRPID != "" {
		if err := svc.EnableWebAuthn(cfg.WebAuthnRPID, cfg.WebAuthnOrigins); err != nil {
			log.Fatalf("webauthn config: %v", err)
		}
		log.Printf("webauthn: enabled (rp id %s, origins %s)", cfg.WebAuthnRPID, cfg.WebAuthnOrigins)
	} else {
		log.Print("webauthn: not configured — the passkey method is off (honest, C1)")
	}
	handler := admin.New(svc)
	enableNotifications(deps, handler)
	// The identity door is the app planes' only window into the users
	// lineage; the admin plane serves it and nothing else task-shaped.
	handler.EnableIdentity(cfg.IdentityToken)
	return handler
}

// buildContentPlane wires lumen-staging/production: the desks with the
// media relay and the queue, and REMOTE authz — every desk bearer is
// introspected against LUMEN_ADMIN_URL (cached ~30 s, fail closed; the
// trust note lives in internal/authz). The signing secret is not even
// bound for this role (config layer), so a pod that leaks it cannot leak
// this process.
func buildContentPlane(deps *dependencies) *admin.Handler {
	cfg := deps.config
	svc := adminsvc.New(deps.store, deps.queueClient, deps.engine, "", throttle.New(0))
	enableMedia(svc, cfg)
	intro := authz.NewRemote(cfg.AdminURL)
	log.Printf("authz: bearer introspection against %s (cache 30s, fail closed)", cfg.AdminURL)
	handler := admin.NewCMS(svc, intro)
	var notifier tasks.Notifier
	if cfg.NotificationToken != "" {
		notifier = notifications.NewRemoteNotifier(cfg.AdminURL, cfg.NotificationToken, cfg.Env)
	} else {
		log.Print("tasks: notifications OFF (no LUMEN_NOTIFICATION_TOKEN — the mutations still commit)")
	}
	enableTasks(deps, handler, identity.NewRemote(cfg.AdminURL, cfg.IdentityToken), notifier)
	// finance is fail-closed on identity: member names and invite search
	// need the admin identity door. ValidateServer already refuses a cms
	// without the token; this branch is defense in depth (never a partial
	// app if the composition root is reused without that validation).
	if cfg.IdentityToken == "" {
		log.Print("finance: OFF — cms requires LUMEN_IDENTITY_TOKEN (defense in depth; ValidateServer should have rejected this config)")
	} else {
		enableFinance(deps, handler, identity.NewRemote(cfg.AdminURL, cfg.IdentityToken))
	}
	return handler
}

// buildAllPlane is the legacy dev wiring — both planes in one process,
// local verification everywhere (desk middleware falls back to it when
// no introspector is configured).
func buildAllPlane(deps *dependencies) *admin.Handler {
	cfg := deps.config
	adminSvc := adminsvc.New(deps.store, deps.queueClient, deps.engine,
		cfg.SessionSecret, throttle.New(0)) // per-replica in-memory backoff (documented)
	enableMedia(adminSvc, cfg)

	if bao.Enabled() {
		baoClient, err := bao.New()
		if err != nil {
			log.Fatalf("bao client: %v", err)
		}

		adminSvc.EnableBao(baoClient)
		log.Print("secrets plane: configured (§9 relay live)")
	} else {
		log.Print("secrets plane: not configured — /admin/bao absent (honest, §9)")
	}

	// role=all serves the union the matrix declares, so dev carries the
	// notifications and tasks routes too (the same env-only token contract).
	handler := admin.New(adminSvc)
	notificationService := enableNotifications(deps, handler)
	handler.EnableIdentity(cfg.IdentityToken)
	taskService := enableTasks(deps, handler, identity.NewLocal(deps.store), notificationService)
	enableFinance(deps, handler, identity.NewLocal(deps.store))
	adminSvc.EnableTasksLifecycle(taskService) // dev-only: the in-process C4 hook
	return handler
}

// enableNotifications mounts the estate-generic notifications module on
// the admin plane's handler: the read/mark routes for every authenticated
// user, and the SEND door when — and only when — the shared token exists.
// The token is env-only (the manual `lumen-notification-token` Secret,
// §5.6 family): never a config binding, never a Bao value, so no ES
// render and no epoch flip rides this in-cluster door.
//
// It returns the service because the tasks module consumes the SAME
// instance as its Notifier: one construction, one rate limiter, one token.
func enableNotifications(deps *dependencies, handler *admin.Handler) *notifications.Service {
	notificationService := notifications.NewService(notifications.NewStore(deps.pool))
	handler.EnableNotifications(notificationService)
	if notificationService.SendEnabled() {
		log.Print("notifications: send door ON (one shared token)")
		return notificationService
	}
	log.Print("notifications: send door OFF (no LUMEN_NOTIFICATION_TOKEN — honest absence)")
	return notificationService
}

// enableTasks mounts the tasks application on the admin/all planes. The cms
// plane owns content only and never calls this; the module's notifier is the
// notifications service the bell already uses.
func enableTasks(deps *dependencies, handler *admin.Handler, directory identity.Directory, notifier tasks.Notifier) *tasks.Service {
	taskService := tasks.NewService(tasks.NewStore(deps.pool), directory, notifier)
	handler.EnableTasks(taskService)
	log.Printf("tasks: enabled on the cms plane (%d routes)", admin.TaskRouteCount)
	return taskService
}

// enableFinance mounts the finance application on the cms plane (and the
// legacy all plane). Its pool is the process pool: there is no new DSN and
// no second database. The directory is the admin identity door; the cms
// caller refuses to enable finance without the token (fail closed).
func enableFinance(deps *dependencies, handler *admin.Handler, directory identity.Directory) {
	financeService := finance.NewService(finance.NewStore(deps.pool), directory)
	handler.EnableFinance(financeService)
	log.Printf("finance: enabled on the cms plane (%d routes)", admin.FinanceRouteCount)
}

func enableMedia(svc *adminsvc.Service, cfg config.Config) {
	if cfg.Media.Bucket == "" {
		log.Print("media: not configured — POST /admin/photos answers 503 honestly (§5)")
		return
	}
	mediaCfg := media.Config{
		Endpoint:     cfg.Media.Endpoint,
		Region:       cfg.Media.Region,
		Bucket:       cfg.Media.Bucket,
		CDNBase:      cfg.Media.CDNBase,
		AccessKey:    cfg.Media.AccessKey,
		SecretKey:    cfg.Media.SecretKey,
		ForcePath:    cfg.Media.ForcePath,
		CreateBucket: cfg.Media.CreateBucket,
	}
	mediaStore, _, err := media.NewS3(context.Background(), mediaCfg)
	if err != nil {
		log.Fatalf("media store: %v", err)
	}
	svc.EnableMedia(mediaStore, mediaCfg.Endpoint, mediaCfg.Bucket, mediaCfg.CDNBase)
	svc.SetMediaPrefix(cfg.Media.Prefix) // applied once at the upload site (§5 coherence)
	log.Printf("media: S3-compatible relay configured (bucket %s, prefix %q, dev create-bucket: %v)",
		cfg.Media.Bucket, cfg.Media.Prefix, cfg.Media.CreateBucket)
}
