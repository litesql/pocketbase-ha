package main

import (
	"database/sql"
	"fmt"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/plugins/ghupdate"
	"ganigeorgiev.com/pocketbase/pocketbase/plugins/jsvm"
	"ganigeorgiev.com/pocketbase/pocketbase/plugins/migratecmd"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/osutils"
	"github.com/litesql/go-ha"
	"github.com/litesql/pocketbase-ha/remote"
)

var (
	bootstrap   = make(chan struct{})
	interceptor = new(ChangeSetInterceptor)
)

func init() {
	drv.Options = []ha.Option{
		ha.WithName(os.Getenv("PB_NAME")),
		ha.WithReplicationURL(os.Getenv("PB_REPLICATION_URL")),
		ha.WithWaitFor(bootstrap),
		ha.WithForcePublishBeforeStart(true),
		ha.WithChangeSetInterceptor(interceptor),
	}

	if isMultiwriterEnabled() {
		drv.Options = append(drv.Options, ha.WithAsyncPublisher())
	} else if async := os.Getenv("PB_ASYNC_PUBLISHER"); async != "" {
		b, err := strconv.ParseBool(async)
		if err != nil {
			log.Fatalf("invalid PB_ASYNC_PUBLISHER: %v", err)
		}
		if b {
			drv.Options = append(drv.Options, ha.WithAsyncPublisher())
		}
	}

	stream := os.Getenv("PB_REPLICATION_STREAM")
	if stream == "" {
		stream = "pb"
	}
	drv.Options = append(drv.Options, ha.WithReplicationStream(stream))

	var embeddedNatsConfig *ha.EmbeddedNatsConfig
	if natsConfigFile := os.Getenv("PB_NATS_CONFIG"); natsConfigFile != "" {
		embeddedNatsConfig = &ha.EmbeddedNatsConfig{
			File: natsConfigFile,
		}
	} else if natsPort := os.Getenv("PB_NATS_PORT"); natsPort != "" {
		port, err := strconv.Atoi(natsPort)
		if err != nil {
			panic("invalid PB_NATS_PORT value: " + err.Error())
		}
		embeddedNatsConfig = &ha.EmbeddedNatsConfig{
			Port:     port,
			StoreDir: os.Getenv("PB_NATS_STORE_DIR"),
		}
	}
	if replicas := os.Getenv("PB_REPLICAS"); replicas != "" {
		replicasInt, err := strconv.Atoi(replicas)
		if err != nil {
			panic("invalid PB_REPLICAS value: " + err.Error())
		}
		drv.Options = append(drv.Options, ha.WithReplicas(replicasInt))
	}
	drv.Options = append(drv.Options, ha.WithEmbeddedNatsConfig(embeddedNatsConfig))

	rowIdentify := os.Getenv("PB_ROW_IDENTIFY")
	if rowIdentify != "" {
		switch rowIdentify {
		case string(ha.PK):
			drv.Options = append(drv.Options, ha.WithRowIdentify(ha.PK))
		case string(ha.Rowid):
			drv.Options = append(drv.Options, ha.WithRowIdentify(ha.Rowid))
		case string(ha.Full):
			drv.Options = append(drv.Options, ha.WithRowIdentify(ha.Full))
		default:
			panic("invaid PB_ROW_IDENTIFY: " + rowIdentify)
		}
	}
	if leader := os.Getenv("PB_STATIC_LEADER"); leader != "" {
		drv.Options = append(drv.Options, ha.WithLeaderProvider(&ha.StaticLeader{
			Target: leader,
		}))
	}
	if redirect := os.Getenv("PB_LOCAL_TARGET"); redirect != "" {
		drv.Options = append(drv.Options, ha.WithLeaderElectionLocalTarget(redirect))
	}

	if grpcPort := os.Getenv("PB_GRPC_PORT"); grpcPort != "" {
		port, err := strconv.Atoi(grpcPort)
		if err != nil {
			panic("invalid PB_GRPC_PORT value: " + err.Error())
		}
		drv.Options = append(drv.Options, ha.WithGrpcPort(port))
	}
	if grpcToken := os.Getenv("PB_GRPC_TOKEN"); grpcToken != "" {
		drv.Options = append(drv.Options, ha.WithGrpcToken(grpcToken))
	}

	if localHistoryMaxAge := os.Getenv("PB_STREAM_MAX_AGE"); localHistoryMaxAge != "" {
		maxAge, err := time.ParseDuration(localHistoryMaxAge)
		if err != nil {
			panic("invalid PB_STREAM_MAX_AGE value: " + err.Error())
		}
		drv.Options = append(drv.Options, ha.WithStreamMaxAge(maxAge))
	} else {
		drv.Options = append(drv.Options, ha.WithStreamMaxAge(72*time.Hour))
	}

	if conflictResolution := os.Getenv("PB_CONFLICT_RESOLUTION"); conflictResolution != "" {
		typ, col, hasCol := strings.Cut(conflictResolution, ":")
		switch strings.ToLower(typ) {
		case "lww":
			drv.Options = append(drv.Options, ha.WithChangeSetInterceptor(ha.NewCompositeInterceptor(ha.NewLastWriterWinsInterceptor(), interceptor)))
		case "column":
			if !hasCol || col == "" {
				panic("invalid PB_CONFLICT_RESOLUTION (column:<col> col cannot be empty) value: " + conflictResolution)
			}
			drv.Options = append(drv.Options, ha.WithChangeSetInterceptor(ha.NewCompositeInterceptor(ha.NewColumnLWWInterceptor(col), interceptor)))
		default:
			panic("invalid PB_CONFLICT_RESOLUTION (use lww or column:<col>) value: " + conflictResolution)
		}
	}

	sql.Register("pb_ha", &drv)

	dbx.BuilderFuncMap["pb_ha"] = dbx.BuilderFuncMap["sqlite"]
}

func main() {
	app := pocketbase.NewWithConfig(pocketbase.Config{
		DBConnect: func(dbPath string) (*dbx.DB, error) {
			if isMultiwriterEnabled() {
				dbPath = fmt.Sprintf("file:%s?vfs=multiwriter&mw_rebase=1", dbPath)
			}
			return dbx.Open("pb_ha", dbPath)
		},
	})

	var hooksDir string
	app.RootCmd.PersistentFlags().StringVar(
		&hooksDir,
		"hooksDir",
		"",
		"the directory with the JS app hooks",
	)

	var hooksWatch bool
	app.RootCmd.PersistentFlags().BoolVar(
		&hooksWatch,
		"hooksWatch",
		true,
		"auto restart the app on pb_hooks file change; it has no effect on Windows",
	)

	var hooksPool int
	app.RootCmd.PersistentFlags().IntVar(
		&hooksPool,
		"hooksPool",
		15,
		"the total prewarm goja.Runtime instances for the JS app hooks execution",
	)

	var migrationsDir string
	app.RootCmd.PersistentFlags().StringVar(
		&migrationsDir,
		"migrationsDir",
		"",
		"the directory with the user defined migrations",
	)

	var automigrate bool
	app.RootCmd.PersistentFlags().BoolVar(
		&automigrate,
		"automigrate",
		true,
		"enable/disable auto migrations",
	)

	var publicDir string
	app.RootCmd.PersistentFlags().StringVar(
		&publicDir,
		"publicDir",
		defaultPublicDir(),
		"the directory to serve static files",
	)

	var indexFallback bool
	app.RootCmd.PersistentFlags().BoolVar(
		&indexFallback,
		"indexFallback",
		true,
		"fallback the request to index.html on missing static path, e.g. when pretty urls are used with SPA",
	)

	app.RootCmd.ParseFlags(os.Args[1:])

	if isMultiwriterEnabled() {
		app.OnBootstrap().BindFunc(func(e *core.BootstrapEvent) error {
			if err := e.Next(); err != nil {
				return err
			}

			var maxConns int
			if threads := os.Getenv("PB_MULTIWRITER_THREADS"); threads != "" {
				threadsInt, err := strconv.Atoi(threads)
				if err != nil {
					panic("invalid PB_MULTIWRITER_THREADS value: " + err.Error())
				}
				maxConns = threadsInt
			} else {
				maxConns = max(runtime.NumCPU(), 4)
			}

			db, ok := e.App.NonconcurrentDB().(interface{ DB() *sql.DB })
			if !ok {
				return fmt.Errorf("nonconcurrent DB does not expose *sql.DB")
			}

			db.DB().SetMaxOpenConns(maxConns)
			db.DB().SetMaxIdleConns(maxConns)

			auxDB, ok := e.App.AuxNonconcurrentDB().(interface{ DB() *sql.DB })
			if !ok {
				return fmt.Errorf("auxiliary nonconcurrent DB does not expose *sql.DB")
			}
			auxDB.DB().SetMaxOpenConns(maxConns)
			auxDB.DB().SetMaxIdleConns(maxConns)
			return nil
		})
	}

	// ---------------------------------------------------------------
	// Plugins and hooks:
	// ---------------------------------------------------------------

	// load jsvm (pb_hooks and pb_migrations)
	jsvm.MustRegister(app, jsvm.Config{
		MigrationsDir: migrationsDir,
		HooksDir:      hooksDir,
		HooksWatch:    hooksWatch,
		HooksPoolSize: hooksPool,
	})

	// migrate command (with js templates)
	migratecmd.MustRegister(app, app.RootCmd, migratecmd.Config{
		TemplateLang: migratecmd.TemplateLangJS,
		Automigrate:  automigrate,
		Dir:          migrationsDir,
	})

	// GitHub selfupdate
	ghupdate.MustRegister(app, app.RootCmd, ghupdate.Config{
		Owner:             "litesql",
		Repo:              "pocketbase-ha",
		ArchiveExecutable: "pocketbase-ha",
	})

	// Remote access to database via gRPC
	remote.Register(app.RootCmd)

	app.OnServe().BindFunc(func(se *core.ServeEvent) error {
		close(bootstrap)

		connector, ok := ha.LookupConnectorByReplicationID("data.db")
		if !ok {
			return fmt.Errorf("connector not found")
		}
		slog.Info("waiting for the leader")
		<-connector.LeaderProvider().Ready()

		if connector.LeaderProvider().IsLeader() {
			// force sync token definition
			_, err := app.ConcurrentDB().Update("_collections",
				dbx.Params{"updated": time.Now().Format("2006-01-02 15:04:05.000Z")},
				dbx.In("name", "_superusers", "users")).Execute()
			if err != nil {
				return fmt.Errorf("failed to sync configure: %w", err)
			}
		}

		superuserEmail := os.Getenv("PB_SUPERUSER_EMAIL")
		superuserPass := os.Getenv("PB_SUPERUSER_PASS")
		if superuserEmail != "" && superuserPass != "" {

			superusersCol, err := app.FindCachedCollectionByNameOrId(core.CollectionNameSuperusers)
			if err != nil {
				return fmt.Errorf("failed to fetch %q collection: %w", core.CollectionNameSuperusers, err)
			}

			superuser, err := app.FindAuthRecordByEmail(superusersCol, superuserEmail)
			if err != nil {
				superuser = core.NewRecord(superusersCol)
			}

			superuser.SetEmail(superuserEmail)
			superuser.SetPassword(superuserPass)

			if err := app.Save(superuser); err != nil {
				return fmt.Errorf("failed to set superuser account: %w", err)
			}
		}

		timeout := 10 * time.Second
		se.Router.BindFunc(apis.WrapStdMiddleware(connector.ForwardToLeader(timeout, "POST", "PUT", "PATCH", "DELETE")))
		se.Router.BindFunc(apis.WrapStdMiddleware(connector.ConsistentReader(timeout, "GET")))
		return se.Next()
	})

	app.OnTerminate().BindFunc(func(e *core.TerminateEvent) error {
		err := e.Next()
		ha.Shutdown()
		return err
	})

	interceptor.app = app
	if err := app.Start(); err != nil {
		log.Fatal(err)
	}
}

type ChangeSetInterceptor struct {
	app core.App
}

func (i *ChangeSetInterceptor) BeforeApply(cs *ha.ChangeSet, _ *sql.Conn) (skip bool, err error) {
	return false, nil
}

func (i *ChangeSetInterceptor) AfterApply(cs *ha.ChangeSet, _ *sql.Conn, err error) error {
	var reloadCollections, reloadSettings bool
	for _, change := range cs.Changes {
		if change.Table == "_collections" {
			reloadCollections = true
		}
		if change.Table == "_params" {
			reloadSettings = true
		}
		m := ModelFromChange(change, err)
		if m == nil {
			continue
		}
		m.TriggerAfterEvent(i.app)
	}
	if err == nil {
		if reloadCollections {
			i.app.ReloadCachedCollections()
		}
		if reloadSettings {
			i.app.ReloadSettings()
		}
	}
	return err
}

var _ core.Model = &Model{}

type Model struct {
	tableName string
	pk        any
	oldPk     any
	new       bool
	eventType string
	err       error
}

func ModelFromChange(c ha.Change, err error) *Model {
	var m Model
	switch c.Operation {
	case "INSERT":
		m.new = true
		m.eventType = core.ModelEventTypeCreate
	case "UPDATE":
		m.oldPk = c.PKOldValues()[0]
		m.eventType = core.ModelEventTypeUpdate
	case "DELETE":
		m.oldPk = c.PKOldValues()[0]
		m.eventType = core.ModelEventTypeDelete
	default:
		return nil
	}
	m.tableName = c.Table
	m.pk = c.PKNewValues()[0]
	m.err = err
	return &m
}

func (m *Model) TableName() string {
	return m.tableName
}

func (m *Model) PK() any {
	return m.pk
}

func (m *Model) LastSavedPK() any {
	return m.oldPk
}

func (m *Model) IsNew() bool {
	return m.new
}

func (m *Model) MarkAsNew() {
	m.oldPk = nil
	m.new = true
}

func (m *Model) MarkAsNotNew() {
	m.oldPk = m.pk
	m.new = false
}

func (m *Model) TriggerAfterEvent(app core.App) {
	event := new(core.ModelEvent)
	event.App = app
	event.Type = m.eventType
	event.Model = m
	switch m.eventType {
	case core.ModelEventTypeCreate:
		m.triggerAfterCreate(app, event)
	case core.ModelEventTypeUpdate:
		m.triggerAfterUpdate(app, event)
	case core.ModelEventTypeDelete:
		m.triggerAfterDelete(app, event)
	}
}

func (m *Model) triggerAfterCreate(app core.App, event *core.ModelEvent) {
	if m.err != nil {
		app.OnModelAfterCreateError().Trigger(&core.ModelErrorEvent{
			ModelEvent: *event,
			Error:      m.err,
		})
		return
	}
	app.OnModelAfterCreateSuccess().Trigger(event)
}

func (m *Model) triggerAfterUpdate(app core.App, event *core.ModelEvent) {
	if m.err != nil {
		app.OnModelAfterUpdateError().Trigger(&core.ModelErrorEvent{
			ModelEvent: *event,
			Error:      m.err,
		})
		return
	}
	app.OnModelAfterUpdateSuccess().Trigger(event)
}

func (m *Model) triggerAfterDelete(app core.App, event *core.ModelEvent) {
	if m.err != nil {
		app.OnModelAfterDeleteError().Trigger(&core.ModelErrorEvent{
			ModelEvent: *event,
			Error:      m.err,
		})
		return
	}
	app.OnModelAfterDeleteSuccess().Trigger(event)
}

// the default pb_public dir location is relative to the executable
func defaultPublicDir() string {
	if osutils.IsProbablyGoRun() {
		return "./pb_public"
	}

	return filepath.Join(os.Args[0], "../pb_public")
}

func isMultiwriterEnabled() bool {
	if multiwriter := os.Getenv("PB_MULTIWRITER"); multiwriter != "" {
		b, err := strconv.ParseBool(multiwriter)
		if err != nil {
			log.Fatalf("invalid PB_MULTIWRITER: %v", err)
		}
		return b
	}
	return false
}
