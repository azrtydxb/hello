// Command hello-control is Hello's management and control-plane service.
package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/azrtydxb/hello/internal/ai"
	"github.com/azrtydxb/hello/internal/ai/assistant"
	"github.com/azrtydxb/hello/internal/ai/detect"
	"github.com/azrtydxb/hello/internal/ai/proposal"
	"github.com/azrtydxb/hello/internal/api"
	"github.com/azrtydxb/hello/internal/apispec"
	"github.com/azrtydxb/hello/internal/auth"
	"github.com/azrtydxb/hello/internal/config"
	hellodb "github.com/azrtydxb/hello/internal/db"
	"github.com/azrtydxb/hello/internal/directory"
	"github.com/azrtydxb/hello/internal/directory/dirstore"
	"github.com/azrtydxb/hello/internal/events"
	"github.com/azrtydxb/hello/internal/fax"
	"github.com/azrtydxb/hello/internal/mailer"
	"github.com/azrtydxb/hello/internal/messaging"
	"github.com/azrtydxb/hello/internal/messaging/inboxevents"
	"github.com/azrtydxb/hello/internal/messaging/media"
	"github.com/azrtydxb/hello/internal/messaging/msgai"
	"github.com/azrtydxb/hello/internal/messaging/router"
	"github.com/azrtydxb/hello/internal/migrate"
	"github.com/azrtydxb/hello/internal/oauth"
	"github.com/azrtydxb/hello/internal/originate"
	"github.com/azrtydxb/hello/internal/prov"
	"github.com/azrtydxb/hello/internal/prov/redirect"
	"github.com/azrtydxb/hello/internal/safehttp"
	"github.com/azrtydxb/hello/internal/scim"
	"github.com/azrtydxb/hello/internal/secret"
	"github.com/azrtydxb/hello/internal/slack"
	"github.com/azrtydxb/hello/internal/sso"
	"github.com/azrtydxb/hello/internal/store"
	"github.com/azrtydxb/hello/internal/telemetry"
	"github.com/azrtydxb/hello/internal/turn"
	"github.com/azrtydxb/hello/internal/version"
	"github.com/azrtydxb/hello/internal/vkconn"
	"github.com/azrtydxb/hello/internal/webhook"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/valkey-io/valkey-go"
)

const (
	// bootstrapRetry is how often serve retries creating the bootstrap admin
	// while the database is unreachable or not yet migrated.
	bootstrapRetry = 5 * time.Second
	// pruneEvery is how often expired sessions are deleted.
	pruneEvery = time.Hour
)

const usage = "usage: hello-control serve | migrate up | migrate status | user add [--role viewer|operator|admin] <username> < password | user 2fa-reset <username> | backup restore --from <object-key>"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "hello-control:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cfg, err := config.LoadControl(os.Getenv)
	if err != nil {
		return fmt.Errorf("invalid configuration:\n%w", err)
	}
	log := telemetry.NewLogger(os.Stderr, cfg.LogLevel, "hello-control", cfg.NodeID)

	// OpenDB does not connect; an unreachable database surfaces in
	// readiness (serve) or as the command's error (migrate).
	db := stdlib.OpenDB(*cfg.Database)
	defer func() { _ = db.Close() }()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	switch {
	case len(args) == 1 && args[0] == "serve":
		if cfg.MigrateOnStart {
			if err := migrateOnStart(ctx, db, log); err != nil {
				return fmt.Errorf("HELLO_MIGRATE_ON_START: %w", err)
			}
		}
		return serve(ctx, cfg, log, db)
	case len(args) == 2 && args[0] == "migrate" && args[1] == "up":
		n, err := migrate.Up(ctx, db)
		if err != nil {
			return err
		}
		log.Info("migrations applied", "count", n)
		return nil
	case len(args) == 2 && args[0] == "migrate" && args[1] == "status":
		rep, err := migrate.Status(ctx, db)
		if err != nil {
			return err
		}
		printStatus(os.Stdout, rep)
		return nil
	case len(args) >= 2 && args[0] == "backup" && args[1] == "restore":
		return backupRestore(ctx, cfg, db, log, args[2:], os.Getenv, os.Stdin, os.Stdout)
	case len(args) >= 2 && args[0] == "user" && args[1] == "add":
		return userAdd(ctx, store.New(db, log), args[2:], os.Stdin, os.Stdout)
	case len(args) == 3 && args[0] == "user" && args[1] == "2fa-reset":
		return user2FAReset(ctx, store.New(db, log), args[2], os.Stdout)
	}
	return fmt.Errorf("%s", usage)
}

func serve(ctx context.Context, cfg config.Control, log *slog.Logger, db *sql.DB) error {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.HTTPAddr)
	if err != nil {
		return err
	}
	log.Info("starting", "version", version.Version, "commit", version.Commit, "config", cfg)
	// Valkey backs the live views, trunk status and the cluster view, not
	// management, so serving starts without it. In Sentinel mode vkconn.New
	// waits for a sentinel; until it returns, those views answer 503.
	vkc := vkconn.Config{Addr: cfg.ValkeyAddr, Sentinels: cfg.ValkeySentinels, Master: cfg.ValkeyMaster}
	vk := api.NewLazyValkey(vkc.Sentinel())
	defer vk.Close()
	go connectValkey(ctx, vkc, vk, log)

	// config.LoadControl has already checked the key's shape.
	box, err := secret.New(cfg.SecretKey)
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("HELLO_SECRET_KEY: %w", err)
	}
	deployment := redirect.Deployment(cfg.Prov.Redirect)
	settings := provSettings(cfg, deployment)
	// The HA node list (S-20): the cluster poller fills it, and phones that
	// register with a hello-sip node directly get the other nodes as backups.
	sipNodes := &api.SIPNodeList{}
	settings.SIPNodes = sipNodes.Addrs
	st := store.New(db, log).WithSecretBox(box).WithProv(settings)
	go bootstrap(ctx, st, cfg.BootstrapAdminPassword, log)
	go pruneSessions(ctx, st, log)
	go seedFeatureCodes(ctx, st, log)
	go adoptWifiEAP(ctx, st, log)

	// The voicemail object store and the email worker are the Phase 4
	// control-plane services (spec contract 6, S-8). minio.New does not
	// dial, so an unreachable MinIO surfaces on first use.
	objs, err := api.NewMinioObjects(cfg.MinioEndpoint, cfg.MinioAccessKey, cfg.MinioSecretKey, cfg.MinioSecure)
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("MINIO_ENDPOINT: %w", err)
	}
	go ensureBuckets(ctx, objs, log)
	metrics := telemetry.NewMetrics("hello-control", version.Version, version.Commit)
	provMetrics := prov.NewMetrics(metrics.Registry)
	if err := startLDAP(ctx, cfg, st, vk, log); err != nil {
		log.Error("ldap directory", "error", err)
		os.Exit(1)
	}
	if err := startProv(ctx, cfg, st, objs, vk, deployment, provMetrics, log); err != nil {
		_ = ln.Close()
		return fmt.Errorf("HELLO_PROV_ADDR: %w", err)
	}
	go runMailer(ctx, envSMTP(cfg), st, objs, log)
	faxCfg, err := startFax(ctx, cfg, st, log)
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("MINIO_ENDPOINT: %w", err)
	}
	startVideoRecording(ctx, cfg.RecordingVideoQuotaGB, st, objs, metrics.Registry, log)
	msgMetrics := messaging.NewMetrics(metrics.Registry)
	// The inbox's events join the integrations pipeline (spec
	// messaging-channels M-23): they go on the event stream this replica's
	// event service ingests, and so to webhooks, automation triggers and
	// the event stream.
	inboxEmitter := events.NewEmitter(events.LazyAppender{Client: vk.Client}, events.NewEmitterMetrics(metrics.Registry),
		log.With("component", "inbox-events"))
	go inboxEmitter.Run(ctx)
	st.WithMessagingEvents(&inboxevents.Sink{Data: st, Out: inboxEmitter, Log: log.With("component", "inbox-events")})
	// Provider-side deletions of erased or redacted texts (spec M-20): an
	// erase tries them at once, this worker retries what is left.
	msgRedactor := &messaging.Redactor{Store: st, Metrics: messaging.NewRedactMetrics(metrics.Registry), Log: log.With("component", "redact")}
	go msgRedactor.Run(ctx)
	// The inbox's attachments (spec messaging-channels M-18) live in the
	// media bucket under msg/.
	msgObjects, err := media.NewObjects(cfg.MinioEndpoint, cfg.MinioAccessKey, cfg.MinioSecretKey, cfg.MinioSecure)
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("MINIO_ENDPOINT: %w", err)
	}
	msgMedia := &media.Worker{Store: st, Objects: msgObjects, Max: cfg.MsgMediaMax, Log: log.With("component", "messaging-media"),
		Count: func(result string) { msgMetrics.Media.WithLabelValues(result).Inc() }}
	go runInboxMaintenance(ctx, st, vk, cfg.NodeID, msgMetrics, msgMedia, log)
	go runCarrierWorkers(ctx, st, msgMetrics, log)
	go runMediaFetcher(ctx, msgMedia, log)
	go runInboxNotifier(ctx, envSMTP(cfg), st, log)
	go runMessageRouter(ctx, st, routerLive{vk}, router.NewMetrics(metrics.Registry), log)
	if _, err := startChat(ctx, cfg, st, box, vk, msgObjects, effectiveSMTP(st, envSMTP(cfg)), metrics.Registry, log); err != nil {
		_ = ln.Close()
		return fmt.Errorf("HELLO_MSG_CHAT_LAN_ADDR: %w", err)
	}

	// Scheduled and manual backups, and restore (spec pbx-gaps S-2 to S-4).
	// Every replica runs the scheduler; the run itself is taken under an
	// advisory lock, so one replica does it.
	backups, err := newBackupService(cfg, st, db, vk, metrics.Registry, log)
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("backup: %w", err)
	}
	go backups.Serve(ctx)

	// External AI access (spec ai-external-access): the OAuth
	// authorization server and /mcp, only with HELLO_PUBLIC_URL.
	as, err := newAuthServer(cfg.AI, st, vk, metrics.Registry, log)
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("HELLO_PUBLIC_URL: %w", err)
	}
	// Hello's own OAuth apps (spec integrations I-32): the dialer.
	if as != nil {
		for _, c := range oauth.PreregisteredClients(cfg.AI.PublicURL) {
			if err := st.UpsertPreregisteredClient(ctx, c); err != nil {
				log.Warn("could not register a first-party OAuth client", "client", c.ID, "error", err)
			}
		}
	}
	// The in-product AI agent (spec ai-agent): off, starting nothing,
	// unless HELLO_AI_BASE_URL and HELLO_AI_MODEL are set.
	agent, err := ai.NewWith(cfg.AIAgent, st, nil, metrics.Registry, log, ai.Options{Replica: cfg.NodeID})
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("HELLO_AI_*: %w", err)
	}
	if on, reason := agent.Enabled(); on {
		go func() {
			agent.SetValkey(awaitValkey(ctx, vk))
		}()
		go agent.Run(ctx)
	} else {
		log.Info("ai agent off", "reason", reason)
	}
	// The inbox AI (spec messaging-channels M-30): triage, drafts and
	// auto-replies through the agent's model; with the agent off it marks the
	// queued runs skipped.
	go runInboxAI(ctx, st, agent, cfg.MsgAIAuto, msgai.NewMetrics(metrics.Registry), log)
	// Call events (spec integrations I-35): consume the stream hello-sip
	// appends to, store it, and fan it out to the SSE clients of this pod.
	// CRM connectors (spec integrations I-47): their hook queues calls in
	// the ingest transaction, so it is registered before the service runs.
	crmSvc := newCRM(cfg, st, hellodb.New(db, log), box, vk, metrics.Registry, &crmLinks{Store: st, PublicURL: cfg.AI.PublicURL}, crmAudio{st: st, objs: objs}, log)
	evSvc := &events.Service{
		Hooks: []events.TxHook{crmSvc.Hook},
		DB:    hellodb.New(db, log), Valkey: vk.Client, Locker: st, Consumer: cfg.NodeID,
		RetentionDays: cfg.EventRetentionDays, Log: log.With("component", "events"),
		Metrics: events.NewServiceMetrics(metrics.Registry),
	}
	// Outbound webhooks (spec integrations I-42): a delivery is queued in
	// the ingest transaction of every event that matches an endpoint, and
	// the dispatcher on each replica sends the due ones.
	hooks := &webhook.Service{
		Store: &webhook.PG{DB: hellodb.New(db, log)}, Box: box, AllowedCIDRs: cfg.IntegrationsAllowedCIDRs,
		Log: log.With("component", "webhooks"), Enrich: inboxWebhookEnricher(st),
	}
	evSvc.Hooks = append(evSvc.Hooks, hooks.Hook())
	// Slack notifications (spec integrations P17): queued in the same
	// ingest transaction, sent by a worker on each replica.
	slackSvc := &slack.Service{Store: &slack.PG{DB: hellodb.New(db, log)}, Box: box, PublicURL: cfg.AI.PublicURL, Log: log.With("component", "slack")}
	evSvc.Hooks = append(evSvc.Hooks, slackSvc.Hook())
	slackWorker := &slack.Worker{Svc: slackSvc, Metrics: slack.NewMetrics(metrics.Registry), Log: log.With("component", "slack")}
	go slackWorker.Run(ctx)
	dispatcher := &webhook.Dispatcher{
		Svc: hooks, Locker: st, Metrics: webhook.NewMetrics(metrics.Registry), Log: log.With("component", "webhooks"),
		RetentionDays: cfg.EventRetentionDays,
		Notify: webhook.MailNotifier(st.AdminEmails, func(ctx context.Context) (mailer.Settings, bool, error) {
			s, source, err := api.EffectiveSMTP(ctx, st, envSMTP(cfg))
			if err != nil || source == api.SMTPNone || s.Validate() != nil {
				return mailer.Settings{}, false, err
			}
			return s, true, nil
		}, nil, log.With("component", "webhooks")),
	}
	go dispatcher.Run(ctx)
	// Directory sync (spec integrations P8): connectors read their source and
	// sync users; one replica runs a connector, the one holding its lock.
	// SCIM (spec integrations P10): identity providers push to /scim/v2; the
	// pushed resources are the source of the scim connector kind.
	scimStore := &scim.PG{DB: hellodb.New(db, log)}
	dirEngine := &directory.Engine{
		// Range auto-provisioning (P12) creates extensions through the
		// configuration store, with its numbering rules and routing check.
		Store: &directory.PG{DB: hellodb.New(db, log), Box: box, Provisioner: &dirstore.Provisioner{Store: st, Realm: cfg.SIPDomain}},
		Drivers: map[string]directory.Driver{
			directory.KindLDAP: directory.LDAP{}, directory.KindGoogle: directory.Google{}, directory.KindEntra: directory.Entra{},
			directory.KindSCIM: scim.Driver{Store: scimStore},
		},
		Metrics:        directory.NewMetrics(metrics.Registry),
		Log:            log.With("component", "directory"),
		Replica:        cfg.NodeID,
		AllowPlaintext: cfg.DirectoryAllowPlaintextLDAP,
		Allow:          cfg.IntegrationsAllowedCIDRs,
		Notify: directory.MailNotifier(st.AdminEmails, func(ctx context.Context) (mailer.Settings, bool, error) {
			s, source, err := api.EffectiveSMTP(ctx, st, envSMTP(cfg))
			if err != nil || source == api.SMTPNone || s.Validate() != nil {
				return mailer.Settings{}, false, err
			}
			return s, true, nil
		}, nil, log.With("component", "directory")),
	}
	// Single sign-on (spec integrations P11): OIDC through Google or Entra
	// and the LDAP bind login of AD-synced users. The sign-in state and the
	// throttles live in Valkey; without HELLO_PUBLIC_URL SSO is off.
	ssoSvc := &sso.Service{
		Store: &sso.PG{DB: hellodb.New(db, log), Box: box}, PublicURL: cfg.AI.PublicURL,
		States: sso.ValkeyStates{Client: vk.Client}, Throttle: sso.ValkeyThrottle{Client: vk.Client},
		Directory: dirEngine, Metrics: sso.NewMetrics(metrics.Registry), Log: log.With("component", "sso"),
	}
	dirEngine.LoginCheck = ssoSvc.ProviderEnabled
	go dirEngine.Run(ctx)
	var scimSvc api.SCIMService
	if cfg.AI.PublicURL != "" {
		scimSvc = &scim.Service{Store: scimStore, Engine: dirEngine, PublicURL: cfg.AI.PublicURL,
			Metrics: scim.NewMetrics(metrics.Registry), Log: log.With("component", "scim")}
	}
	go evSvc.Run(ctx)
	go crmSvc.Run(ctx)
	if err := startSyslog(ctx, cfg.Syslog, st, vk, metrics.Registry, log); err != nil {
		_ = ln.Close()
		return fmt.Errorf("HELLO_SYSLOG_*: %w", err)
	}
	// Click-to-call (spec I-37): close the requests a dead SIP node left
	// open and copy the states the nodes post into their rows.
	sweeper := &originate.Sweeper{Store: st, Live: vk, Lock: st, Log: log.With("component", "originate")}
	go sweeper.Run(ctx)
	registerClientDevices(ctx, st, metrics.Registry)
	apiCfg := api.Config{
		CRM:          crmSvc.Service,
		Slack:        slackSvc,
		Directory:    dirEngine,
		SCIM:         scimSvc,
		SSO:          ssoSvc,
		Events:       evSvc,
		Webhooks:     hooks,
		AIAgent:      agent,
		Store:        st,
		Live:         vk,
		Queues:       vk,
		Callbacks:    st.QueueCallbacks(),
		Fax:          faxCfg,
		MediaObjects: msgObjects,
		MediaMax:     cfg.MsgMediaMax,
		Trunks:       vk,
		Cluster:      vk,
		Valkey:       vk,
		PageTests:    vk,
		Parked:       vk,
		DoorCalls:    vk,
		DoorTriggers: vk,
		CameraHTTP: &http.Client{
			Transport:     safehttp.NewTransport(safehttp.Options{Allow: cfg.DoorCameraAllow}),
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		Objects:         objs,
		Backups:         backups,
		Maintenance:     backups.Maintenance,
		Diagnostics:     vk,
		WebRTC:          vk,
		Syslog:          vk,
		AuthFailLimit:   cfg.AuthFailLimit,
		EmailDelivery:   cfg.SmtpHost != "",
		SMTPEnv:         envSMTP(cfg),
		DefaultTimeZone: cfg.Prov.Timezone,
		ProvStore:       st,
		Phonebooks:      st,
		Conferences:     st,
		TwoFactor:       st,
		TwoFALogins:     api.NewTwoFactorMetrics(metrics.Registry),
		Batches:         st,
		BatchMetrics:    api.NewBatchMetrics(metrics.Registry),
		LinkMetrics:     api.NewLinkMetrics(metrics.Registry, func() float64 { return activeRecordingLinks(ctx, st) }),
		ConferenceLive:  vk,
		Messages:        st,
		Clients:         st,
		ClientAuth:      clientConfig(cfg, metrics.Registry),
		Inbox:           st,
		MsgRedactor:     msgRedactor,
		MessagingAIAuto: cfg.MsgAIAuto,
		Blocklist:       st,
		Dialing:         cfg.Dial,
		PromptLanguage:  cfg.VoicePromptLanguage,
		Prov:            provAPI(cfg, settings, deployment, objs, log),
		SIPDomain:       cfg.SIPDomain,
		SessionTTL:      cfg.SessionTTL,
		Log:             log,
	}
	apiCfg.Originate, apiCfg.OriginateLive = st, vk
	apiCfg.OriginateMetrics = api.NewOriginateMetrics(metrics.Registry)
	// Proposals (spec ai-agent) exist only while the agent is on; reads in
	// their validation replay through the API handler built just below.
	var (
		validator    *proposal.SchemaValidator
		assistantAPI lateHandler
	)
	if on, _ := agent.Enabled(); on {
		spec, err := apispec.Load(api.OpenAPI())
		if err == nil {
			validator, err = proposal.NewValidator(spec, nil, st)
		}
		if err != nil {
			_ = ln.Close()
			return fmt.Errorf("ai proposals: %w", err)
		}
		props := proposal.NewStore(hellodb.New(db, log), validator)
		props.OnStatus = func(source string, st proposal.Status) {
			agent.Metrics().Proposal(proposalSource(source), string(st))
		}
		apiCfg.Proposals = props
		apiCfg.Findings = st
		// The chat assistant (spec S-6 to S-9): its tools replay through the
		// API handler built below, its proposals through the same validator
		// and store as every other proposal.
		assist, err := assistant.New(assistant.Config{
			Store:     st,
			Tasks:     agent.Tasks,
			DataBlock: ai.DataBlock,
			Generate: func(ctx context.Context, c ai.Call[assistant.Answer]) (assistant.Answer, ai.Usage, error) {
				return ai.Generate(ctx, agent, c)
			},
			API:       &assistantAPI,
			Spec:      spec,
			Proposals: &assistant.Proposals{Validator: validator, Store: props, Applier: props},
			MaxSteps:  cfg.AIAgent.MaxSteps,
			Log:       log,
			ToolCalls: agent.Metrics().ToolCall,
		})
		if err != nil {
			_ = ln.Close()
			return fmt.Errorf("ai assistant: %w", err)
		}
		apiCfg.Assistant = assist
		// The aiops agent (spec S-17): the detectors run without the model,
		// and explain findings through it when it answers.
		if cfg.AIAgent.AIOpsInterval > 0 {
			env := &detect.Env{
				DB: hellodb.New(db, log), Store: st, Live: vk, Cluster: vk,
				VKFunc:        vk.Client,
				AuthFailLimit: cfg.AuthFailLimit,
				Log:           log,
			}
			agent.Scheduler.Register(detect.NewAIOps(env, detect.Options{
				Interval:           cfg.AIAgent.AIOpsInterval,
				ExplainMinInterval: cfg.AIAgent.ExplainMinInterval,
				Generate: func(ctx context.Context, c ai.Call[detect.Explanations]) (detect.Explanations, ai.Usage, error) {
					return ai.Generate(ctx, agent, c)
				},
				Validator: validator,
				Proposals: props,
				Metrics:   agent.Metrics(),
			}))
		}
	}
	if as != nil {
		apiCfg.AI = as
		go pruneOAuth(ctx, as, vk, cfg.NodeID, log)
	}
	apiHandler := api.Handler(apiCfg)
	assistantAPI.Set(apiHandler)
	if validator != nil {
		validator.SetHandler(apiHandler)
	}
	app, err := composeApp(cfg.AI, apiHandler, as, st, metrics.Registry, log)
	if err != nil {
		_ = ln.Close()
		return err
	}

	// The node lifecycle: JOINING until PostgreSQL first answers, READY,
	// UNHEALTHY while it fails, DRAINING on SIGTERM or a drain request
	// (/readyz 503, in-flight requests finish, then exit), OFFLINE after.
	node := api.NewNode(api.NodeOptions{
		ID: cfg.NodeID, HTTPAddr: cfg.HTTPAddr, Version: version.Version,
		Postgres: db.PingContext, Valkey: vk, Revision: st.ConfigRevision,
		App:             app,
		Metrics:         metrics,
		Log:             log,
		DrainDelay:      cfg.DrainDelay,
		ShutdownTimeout: cfg.ShutdownTimeout,
		SIPNodes:        sipNodes,
	})
	err = node.Run(ctx.Done(), ln)
	log.Info("stopped", "error", err)
	return err
}

// seedFeatureCodes inserts the default DTMF codes missing from the table,
// retrying until PostgreSQL answers, without overwriting edited codes.
func seedFeatureCodes(ctx context.Context, st *store.Store, log *slog.Logger) {
	for {
		err := st.EnsureFeatureCodes(ctx, store.DefaultFeatureCodes())
		if err == nil {
			return
		}
		log.Warn("seed feature codes: retrying", "error", err, "retry_in", bootstrapRetry.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(bootstrapRetry):
		}
	}
}

// adoptWifiEAP moves the EAP settings of enterprise Wi-Fi profiles from before
// the shared 802.1X model into 802.1X profiles (migration 00088), retrying
// while the database is not reachable.
func adoptWifiEAP(ctx context.Context, st *store.Store, log *slog.Logger) {
	for {
		n, skipped, err := st.AdoptWifiEAP(ctx)
		if err == nil {
			if n > 0 {
				log.Info("wifi: enterprise profiles moved to 802.1X profiles", "count", n)
			}
			if len(skipped) > 0 {
				log.Warn("wifi: enterprise profiles with an identity an 802.1X profile cannot hold; name an 802.1X profile for them", "profiles", skipped)
			}
			return
		}
		log.Warn("wifi: adopt enterprise profiles: retrying", "error", err, "retry_in", bootstrapRetry.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(bootstrapRetry):
		}
	}
}

// ensureBuckets creates the audio buckets when they are missing (deploy
// usually does; compose dev may not): hello-voicemail since Phase 4, plus
// hello-recordings and hello-announcements since Phase 5.
func ensureBuckets(ctx context.Context, objs *api.MinioObjects, log *slog.Logger) {
	bctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := objs.EnsureBucket(bctx); err != nil {
		log.Warn("voicemail bucket not verified", "bucket", api.VoicemailBucket, "error", err)
	}
	if err := objs.EnsureMediaBuckets(bctx); err != nil {
		log.Warn("media buckets not verified", "error", err)
	}
}

// envSMTP is the SMTP_* environment as mailer settings: used while no
// settings are saved in the console. It keeps the transport behaviour
// deployments had before the console settings: STARTTLS when the server
// offers it (implicit TLS on port 465), clear text otherwise.
func envSMTP(cfg config.Control) mailer.Settings {
	if cfg.SmtpHost == "" {
		return mailer.Settings{}
	}
	sec := mailer.SecurityOpportunistic
	if cfg.SmtpPort == 465 {
		sec = mailer.SecurityTLS
	}
	return mailer.Settings{Host: cfg.SmtpHost, Port: cfg.SmtpPort, Security: sec,
		Username: cfg.SmtpUser, Password: cfg.SmtpPass, From: cfg.SmtpFrom}
}

// startFax wires the fax feature of the control plane (pbx-gaps S-15 to S-17):
// the API's store, the engine client that checks a PDF can be sent, the PDF
// store, the fax-to-email worker and the retention job. The workers run on
// every node; the database queue and a lock keep them to one at a time.
func startFax(ctx context.Context, cfg config.Control, st *store.Store, log *slog.Logger) (api.FaxConfig, error) {
	objs, err := fax.NewObjects(cfg.MinioEndpoint, cfg.MinioAccessKey, cfg.MinioSecretKey, cfg.MinioSecure)
	if err != nil {
		return api.FaxConfig{}, err
	}
	c := api.FaxConfig{Store: st, Objects: objs, Enabled: cfg.Fax.Enabled}
	if cfg.Fax.Enabled {
		c.Engine = &fax.Client{Addr: cfg.Fax.Addr, Token: cfg.Fax.Token}
	}
	smtpEnv := envSMTP(cfg)
	go (&fax.Delivery{
		Queue: st, Objects: objs, Log: log.With("component", "fax-mail"),
		Settings: func(ctx context.Context) (mailer.Settings, bool, error) {
			s, source, err := api.EffectiveSMTP(ctx, st, smtpEnv)
			if err != nil || source == api.SMTPNone {
				return mailer.Settings{}, false, err
			}
			if s.Validate() != nil {
				return mailer.Settings{}, false, nil // unusable settings: wait for a fix
			}
			return s, true, nil
		},
	}).Run(ctx)
	go (&fax.Retention{Store: st, Objects: objs, Locker: st, Days: cfg.Fax.RetentionDays, Log: log.With("component", "fax-retention")}).Run(ctx)
	return c, nil
}

// runMailer starts the voicemail email worker. It runs on every node; the
// database queue hands each notification to one of them, and the SMTP
// settings are read on every pass, so saving them in the console takes
// effect without a restart. Nothing on the SIP path waits for it.
func runMailer(ctx context.Context, env mailer.Settings, st *store.Store, objs *api.MinioObjects, log *slog.Logger) {
	mailer.New(mailer.Config{
		Queue:   queue{st},
		Objects: objs,
		Settings: func(ctx context.Context) (mailer.Settings, bool, error) {
			s, source, err := api.EffectiveSMTP(ctx, st, env)
			if err != nil || source == api.SMTPNone {
				return mailer.Settings{}, false, err
			}
			if verr := s.Validate(); verr != nil {
				return mailer.Settings{}, false, nil // unusable settings: wait for a fix
			}
			return s, true, nil
		},
		Log: log,
	}).Run(ctx)
}

// queue adapts the store's email queue to the mailer's.
type queue struct{ st *store.Store }

func (q queue) FanOut(ctx context.Context, limit int) (int, error) {
	return q.st.FanOutEmails(ctx, limit)
}

func (q queue) Claim(ctx context.Context, limit int, stale time.Duration) ([]mailer.Job, error) {
	js, err := q.st.ClaimEmails(ctx, limit, stale)
	if err != nil {
		return nil, err
	}
	out := make([]mailer.Job, len(js))
	for i, j := range js {
		out[i] = mailer.Job{
			ID: j.ID, MessageID: j.MessageID, To: j.To, Caller: j.Caller, DurationMs: j.DurationMs,
			CreatedAt: j.CreatedAt, Object: j.Object, Attach: j.Attach, Attempts: j.Attempts, Queued: j.QueuedSince,
		}
	}
	return out, nil
}

func (q queue) Finish(ctx context.Context, id int64, r mailer.Result) (string, error) {
	return q.st.FinishEmail(ctx, id, store.EmailResult{Err: r.Err, Final: r.Final, RetryAt: r.RetryAt})
}

// bootstrap creates the first admin, retrying until the database is
// reachable and migrated, or ctx ends.
func bootstrap(ctx context.Context, st *store.Store, password string, log *slog.Logger) {
	if password == "" {
		return
	}
	for {
		err := auth.Bootstrap(ctx, st, password, log)
		if err == nil {
			return
		}
		log.Warn("bootstrap admin user: retrying", "error", err, "retry_in", bootstrapRetry.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(bootstrapRetry):
		}
	}
}

// pruneSessions deletes expired sessions now and then hourly until ctx ends.
func pruneSessions(ctx context.Context, st *store.Store, log *slog.Logger) {
	t := time.NewTicker(pruneEvery)
	defer t.Stop()
	for {
		if n, err := st.PruneSessions(ctx); err != nil {
			log.Warn("prune expired sessions", "error", err)
		} else if n > 0 {
			log.Info("pruned expired sessions", "count", n)
		}
		if err := st.PruneMFA(ctx); err != nil {
			log.Warn("prune mfa challenges", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// awaitValkey returns vk's client once it is connected, nil if ctx ends
// first.
func awaitValkey(ctx context.Context, vk *api.LazyValkey) valkey.Client {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		if c := vk.Client(); c != nil {
			return c
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// connectValkey creates the Valkey client and installs it in vk. A single
// instance returns at once (redialling per command if it is down); Sentinel
// waits until a sentinel answers or ctx ends.
func connectValkey(ctx context.Context, c vkconn.Config, vk *api.LazyValkey, log *slog.Logger) {
	cl, err := vkconn.New(ctx, c, log)
	if cl == nil {
		if ctx.Err() == nil {
			log.Error("valkey client could not be created; live and cluster views stay unavailable", "error", err)
		}
		return
	}
	if err != nil {
		log.Warn("valkey unreachable at startup; live and cluster views unavailable until it is", "error", err)
	}
	vk.Set(cl)
}

// activeRecordingLinks is the hello_recording_links_active reading: the
// links that can still be used, or 0 when the database does not answer in
// time.
func activeRecordingLinks(ctx context.Context, st *store.Store) float64 {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	n, err := st.CountActiveRecordingLinks(ctx)
	if err != nil {
		return 0
	}
	return float64(n)
}

// registerClientDevices exposes hello_client_devices{kind}: the enabled web
// and mobile devices, read from the database at scrape time (0 when it does
// not answer in time). With hello_client_registrations it backs the alert
// "no client registered while some are enrolled" (docs/webrtc.md).
func registerClientDevices(ctx context.Context, st *store.Store, reg prometheus.Registerer) {
	for _, kind := range []string{"web", "mobile"} {
		reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "hello_client_devices", Help: "Enabled web and mobile client devices, by kind.", ConstLabels: prometheus.Labels{"kind": kind},
		}, func() float64 {
			ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			ds, err := st.ListDevices(ctx, kind)
			if err != nil {
				return 0
			}
			n := 0
			for _, d := range ds {
				if d.Enabled {
					n++
				}
			}
			return float64(n)
		}))
	}
}

// clientConfig is the browser softphone's settings: the key derived device
// credentials come from, the cap, and the STUN and TURN servers handed out.
// The shared TURN secret and the key stay in this process; neither is
// logged.
func clientConfig(cfg config.Control, reg prometheus.Registerer) api.ClientConfig {
	c := cfg.Clients
	stun := c.STUNURLs
	if len(stun) == 0 {
		stun = turn.StunFromTurn(c.TURNURLs)
	}
	issued := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "hello_turn_credentials_issued_total", Help: "TURN credentials handed out (ICE servers and device enrolment).",
	})
	candidates := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "hello_webrtc_candidate_type_total", Help: "Client end-of-call reports by the local ICE candidate type of the selected pair (host, srflx, prflx, relay, unknown).",
	}, []string{"type"})
	for _, t := range store.CandidateTypes {
		candidates.WithLabelValues(t)
	}
	reg.MustRegister(issued, candidates)
	return api.ClientConfig{
		AuthKey: c.AuthKey, MaxDevices: c.MaxDevices, WSSURL: c.WSSURL,
		ICE:        turn.Config{STUN: stun, TURN: c.TURNURLs, Secret: c.TURNSecret, TTL: c.TURNTTL},
		TURNIssued: issued, CandidateTypes: candidates,
	}
}
