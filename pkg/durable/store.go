package durable

import (
	"cmp"
	"context"
	"errors"
	"time"

	frameworkdb "github.com/FlyTOmeLight/server-go/db"
	_ "github.com/FlyTOmeLight/server-go/db/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/schema"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/contextbuilder"
)

// Store executes durable transactions. Open owns its pool; New borrows a
// database whose lifetime is managed by the caller.
type Store struct {
	db                   *gorm.DB
	owned                bool
	browserEnabled       bool
	contextPolicyVersion string
}

func Open(ctx context.Context, dsn string) (*Store, error) {
	database, err := frameworkdb.NewDB(ctx, &frameworkdb.Config{
		Driver:       frameworkdb.DriverPostgreSQL,
		DSN:          dsn,
		MaxOpenConns: 20,
		MaxIdleConns: 5,
	})
	if err != nil {
		return nil, err
	}
	return &Store{db: session(database), owned: true}, nil
}

// session applies the settings durable transactions rely on: silent SQL logs,
// UTC timestamps, PostgreSQL error translation, and the underlying dialector.
func session(database *frameworkdb.DB) *gorm.DB {
	handle := database.Session(&gorm.Session{
		Logger:  logger.Default.LogMode(logger.Silent),
		NowFunc: func() time.Time { return time.Now().UTC() },
	})
	if dialect, ok := handle.Dialector.(*frameworkdb.AIBaseDialector); ok {
		handle.Config.Dialector = dialect.GetDialector()
	}
	handle.Config.TranslateError = true
	return handle
}

// New borrows a framework database. The caller owns the connection pool and
// must not close it through Store.
func New(database *frameworkdb.DB) (*Store, error) {
	if database == nil {
		return nil, errors.New("durable store requires a database")
	}
	return &Store{db: session(database)}, nil
}

// WithBrowserEnabled configures browser dispatch before the store starts serving.
func (s *Store) WithBrowserEnabled(enabled bool) *Store {
	s.browserEnabled = enabled
	return s
}

// WithContextPolicyVersion configures new root runs before serving. Empty
// selects v4. Children and goal continuations inherit an existing snapshot.
func (s *Store) WithContextPolicyVersion(version string) *Store {
	s.contextPolicyVersion = version
	return s
}

func (s *Store) inheritedPolicy(snapshot ContextSnapshot) string {
	return cmp.Or(snapshot.PolicyVersion, s.contextPolicyVersion, contextbuilder.PolicyVersionV4)
}

func (s *Store) Close() {
	if s.owned {
		pool, _ := s.db.DB()
		_ = pool.Close()
	}
}

func (s *Store) InitSchema(ctx context.Context) error {
	return schema.Init(ctx, s.db)
}

// DB exposes the borrowed session for tests that inspect stored rows.
func (s *Store) DB() *gorm.DB { return s.db }
