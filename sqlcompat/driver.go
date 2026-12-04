// Package sqlcompat adapts a ckom client to database/sql for scalar queries,
// commands, Native insert batches and non-transactional migrations. To use sql.Open, explicitly call
// sql.Register("ckom", sqlcompat.Driver{}) before opening the DSN.
//
// Wide integers, decimals, UUIDs, IP addresses and clock times use exact
// strings. UInt64 uses int64 when it fits and decimal text otherwise. Date and
// timestamp columns use time.Time. Composite values use JSON text, with Native
// maps represented as ordered entries and Native Variant and Dynamic values
// as tagged objects. Opaque aggregate state bytes can be returned as a Go
// string. SQL NULL is returned as nil.
package sqlcompat

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"slices"
	"sync"

	ckom "github.com/MunMunMiao/go-ckom"
)

var (
	// ErrTransactionsUnsupported indicates an operation outside the Native insert batch contract.
	ErrTransactionsUnsupported = errors.New("sqlcompat: transactions are unsupported")
	// ErrUnsupportedValue identifies a value that cannot be bound or represented.
	ErrUnsupportedValue = errors.New("sqlcompat: unsupported value")
	// ErrNilClient is returned when a constructor is given a nil client.
	ErrNilClient = errors.New("sqlcompat: nil client")
	// ErrClosed is returned when a connector is closed.
	ErrClosed = errors.New("sqlcompat: closed")

	errNilContext = errors.New("sqlcompat: nil context")
)

type options struct {
	clientOpts    []ckom.Option
	execOpts      []ckom.ExecOption
	settings      ckom.Settings
	hasClientOpts bool
	closeClient   bool
	strictUInt64  bool
}

// Option configures a SQL connector.
type Option func(*options)

// WithClientOptions configures the client opened by a DSN. This option requires a DSN.
func WithClientOptions(opts ...ckom.Option) Option {
	opts = slices.Clone(opts)
	return func(o *options) {
		o.hasClientOpts = true
		o.clientOpts = append(o.clientOpts, opts...)
	}
}

// WithExecOptions supplies default options for SQL queries and commands.
func WithExecOptions(opts ...ckom.ExecOption) Option {
	opts = slices.Clone(opts)
	return func(o *options) { o.execOpts = append(o.execOpts, opts...) }
}

// WithSettings supplies connector-level default ClickHouse settings.
func WithSettings(settings ckom.Settings) Option {
	settings = settings.Clone()
	return func(o *options) { o.settings = settings }
}

// WithCloseClient controls client ownership. DSN connectors own the client by
// default. Connectors for an existing client borrow it by default.
func WithCloseClient(close bool) Option {
	return func(o *options) { o.closeClient = close }
}

// WithUInt64OverflowError makes values above MaxInt64 fail instead of returning
// their exact base-10 string representation.
func WithUInt64OverflowError(reject bool) Option {
	return func(o *options) { o.strictUInt64 = reject }
}

func connectorOptions(owned bool, opts []Option) (options, error) {
	o := options{closeClient: owned}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return o, ckom.ValidateSettings(o.settings)
}

// NewConnector wraps an existing client for use with sql.OpenDB. The connector
// also implements io.Closer. For owned clients, active connections can finish
// before the last connection closes the client.
func NewConnector(client *ckom.Client, opts ...Option) (driver.Connector, error) {
	if client == nil {
		return nil, ErrNilClient
	}
	o, err := connectorOptions(false, opts)
	if err != nil {
		return nil, err
	}
	if o.hasClientOpts {
		return nil, errors.New("sqlcompat: WithClientOptions requires a DSN")
	}
	return &connector{client: client.WithSettings(o.settings), options: o, driver: Driver{}}, nil
}

// OpenDB wraps an existing ckom client in a database/sql connection pool.
func OpenDB(client *ckom.Client, opts ...Option) (*sql.DB, error) {
	c, err := NewConnector(client, opts...)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(c), nil
}

// OpenConnectorDSN creates a connector and a ckom client from a DSN.
func OpenConnectorDSN(dsn string, opts ...Option) (driver.Connector, error) {
	return Driver{Options: opts}.OpenConnector(dsn)
}

// Driver is an opt-in database/sql driver for ClickHouse DSNs.
type Driver struct {
	Options []Option
}

// OpenConnector opens the client used by the driver's database/sql pool.
func (d Driver) OpenConnector(name string) (driver.Connector, error) {
	c, err := d.openConnector(name)
	if err != nil {
		return nil, err
	}
	return c, nil
}

func (d Driver) openConnector(dsn string) (*connector, error) {
	o, err := connectorOptions(true, d.Options)
	if err != nil {
		return nil, err
	}
	client, err := ckom.OpenDSN(dsn, o.clientOpts...)
	if err != nil {
		// Even an error from a user-supplied client option may include credentials.
		return nil, errors.New("sqlcompat: could not open ClickHouse DSN")
	}
	d.Options = slices.Clone(d.Options)
	return &connector{client: client.WithSettings(o.settings), options: o, driver: d}, nil
}

// Open creates a single logical connection that closes its connector on Close.
func (d Driver) Open(name string) (driver.Conn, error) {
	c, err := d.openConnector(name)
	if err != nil {
		return nil, err
	}
	return &conn{connector: c, closeResource: c.Close}, nil
}

type connector struct {
	client  *ckom.Client
	options options
	driver  Driver

	mu     sync.Mutex
	active int
	closed bool
}

func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	if ctx == nil {
		return nil, errNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, ErrClosed
	}
	c.active++
	return &conn{connector: c, closeResource: c.release}, nil
}

func (c *connector) Driver() driver.Driver { return c.driver }

func (c *connector) Close() error {
	c.mu.Lock()
	c.closed = true
	closeClient := c.options.closeClient && c.active == 0
	c.mu.Unlock()
	if closeClient {
		return c.client.Close()
	}
	return nil
}

func (c *connector) release() error {
	c.mu.Lock()
	c.active--
	closeClient := c.options.closeClient && c.closed && c.active == 0
	c.mu.Unlock()
	if closeClient {
		return c.client.Close()
	}
	return nil
}

var (
	_ driver.Driver        = Driver{}
	_ driver.DriverContext = Driver{}
	_ driver.Connector     = (*connector)(nil)
	_ io.Closer            = (*connector)(nil)
)
