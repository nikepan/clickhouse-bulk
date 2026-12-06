package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	// debug stuff
	_ "net/http/pprof"
	"runtime"
	"runtime/debug"

	"github.com/labstack/echo/v5"
	"github.com/labstack/echo/v5/middleware"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// auth headers of the clickhouse http interface
const headerUser = "X-ClickHouse-User"
const headerKey = "X-ClickHouse-Key"

// time to finish in-flight requests after a stop signal
const shutdownTimeout = 5 * time.Second

// Server - main server object
type Server struct {
	Listen     string
	Collector  *Collector
	Debug      bool
	LogQueries bool
	echo       *echo.Echo
}

// Status - response status struct
type Status struct {
	Status    string                       `json:"status"`
	SendQueue int                          `json:"send_queue,omitempty"`
	Servers   map[string]*ClickhouseServer `json:"servers,omitempty"`
	Tables    map[string]*Table            `json:"tables,omitempty"`
}

// NewServer - create server
func NewServer(listen string, collector *Collector, debug bool, logQueries bool) *Server {
	return &Server{listen, collector, debug, logQueries, echo.New()}
}

// requestCredentials - get credentials of the incoming request: basic auth
// first, X-ClickHouse-User/X-ClickHouse-Key headers after it. Credentials
// already passed in the query string are left alone, sending a second user
// to clickhouse would only make the request ambiguous.
func requestCredentials(r *http.Request, query string) (user string, password string, ok bool) {
	if user, password, ok = r.BasicAuth(); ok {
		return user, password, true
	}
	user = r.Header.Get(headerUser)
	if user == "" || HasQueryParam(query, "user") {
		return "", "", false
	}
	// key is optional: a user may have an empty password
	return user, r.Header.Get(headerKey), true
}

func (server *Server) writeHandler(c *echo.Context) error {
	q, _ := io.ReadAll(c.Request().Body)
	s := string(q)

	if server.Debug {
		log.Printf("DEBUG: query %+v %+v\n", RedactQuery(c.QueryString()), s)
	}

	qs := c.QueryString()
	user, password, ok := requestCredentials(c.Request(), qs)
	if ok {
		auth := "user=" + url.QueryEscape(user) + "&password=" + url.QueryEscape(password)
		if qs == "" {
			qs = auth
		} else {
			qs = auth + "&" + qs
		}
	}
	params, content, insert := server.Collector.ParseQuery(qs, s)
	if insert {
		if len(content) == 0 {
			log.Printf("INFO: empty insert params: [%+v] content: [%+v]\n", RedactQuery(params), content)
			return c.String(http.StatusInternalServerError, "Empty insert\n")
		}
		server.Collector.Push(params, content)
		return c.String(http.StatusOK, "")
	}
	resp, status, _ := server.Collector.Sender.SendQuery(&ClickhouseRequest{Params: qs, Content: s, isInsert: false})
	return c.String(status, resp)
}

func (server *Server) statusHandler(c *echo.Context) error {
	return c.JSON(200, Status{Status: "ok"})
}

func (server *Server) gcHandler(c *echo.Context) error {
	runtime.GC()
	return c.JSON(200, Status{Status: "GC"})
}

func (server *Server) freeMemHandler(c *echo.Context) error {
	debug.FreeOSMemory()
	return c.JSON(200, Status{Status: "freeMem"})
}

// manual trigger for cleaning tables
func (server *Server) tablesCleanHandler(c *echo.Context) error {
	server.Collector.CleanEmptyTables()
	return c.JSON(200, Status{Status: "cleaned empty tables"})
}

// SetBodyLimit - reject requests with body larger than limit (e.g. "100M", see ParseByteSize)
func (server *Server) SetBodyLimit(limit string) error {
	size, err := ParseByteSize(limit)
	if err != nil {
		return err
	}
	server.echo.Use(middleware.BodyLimit(size))
	return nil
}

// Start - run http server until ctx is cancelled, then shut it down gracefully.
// Returns nil after a clean shutdown.
func (server *Server) Start(ctx context.Context, cnf Config) error {
	var shutdownErr error
	sc := echo.StartConfig{
		Address:         server.Listen,
		HideBanner:      true,
		HidePort:        true,
		GracefulTimeout: shutdownTimeout,
		// called before Start returns, no extra sync needed
		OnShutdownError: func(err error) { shutdownErr = err },
		BeforeServeFunc: func(s *http.Server) error {
			// echo v5 sets a 30s ReadTimeout, which would cut off slow
			// uploads of big inserts; keep the v4 behavior (no timeout)
			s.ReadTimeout = 0
			return nil
		},
	}
	var err error
	if cnf.UseTLS {
		// read files ourselves: echo resolves string paths with os.DirFS("."),
		// which rejects absolute paths
		var cert, key []byte
		if cert, err = os.ReadFile(cnf.TLSCertFile); err != nil {
			return fmt.Errorf("read tls cert: %w", err)
		}
		if key, err = os.ReadFile(cnf.TLSKeyFile); err != nil {
			return fmt.Errorf("read tls key: %w", err)
		}
		err = sc.StartTLS(ctx, server.echo, cert, key)
	} else {
		err = sc.Start(ctx, server.echo)
	}
	if err != nil {
		return err
	}
	return shutdownErr
}

// InitServer - run server
func InitServer(listen string, collector *Collector, debug bool, logQueries bool) *Server {
	server := NewServer(listen, collector, debug, logQueries)
	server.echo.POST("/", server.writeHandler)
	server.echo.GET("/status", server.statusHandler)
	server.echo.GET("/metrics", echo.WrapHandler(promhttp.Handler()))
	if debug {
		// debug endpoints expose internals and have no auth,
		// keep them off unless debug mode is enabled explicitly
		server.echo.GET("/debug/gc", server.gcHandler)
		server.echo.GET("/debug/freemem", server.freeMemHandler)
		server.echo.GET("/debug/pprof/*", echo.WrapHandler(http.DefaultServeMux))
		server.echo.GET("/debug/tables-clean", server.tablesCleanHandler)
	}

	return server
}

// SafeQuit - safe prepare to quit
func SafeQuit(collect *Collector, sender Sender) {
	collect.FlushAll()
	if count := sender.Len(); count > 0 {
		log.Printf("Sending %+v tables\n", count)
	}
	collect.WaitFlush()
}

// RunServer - run all
func RunServer(cnf Config) {
	InitMetrics(cnf.MetricsPrefix)
	dumper := NewDumper(cnf.DumpDir)
	sender := NewClickhouse(cnf.Clickhouse.DownTimeout, cnf.Clickhouse.ConnectTimeout, cnf.Clickhouse.SendTimeout, cnf.Clickhouse.TLSServerName, cnf.Clickhouse.TLSSkipVerify)
	sender.Dumper = dumper
	for _, url := range cnf.Clickhouse.Servers {
		sender.AddServer(url, cnf.LogQueries)
	}

	collect := NewCollector(sender, cnf.FlushCount, cnf.FlushInterval, cnf.CleanInterval, cnf.RemoveQueryID)

	srv := InitServer(cnf.Listen, collect, cnf.Debug, cnf.LogQueries)
	if cnf.MaxBodySize != "" {
		if err := srv.SetBodyLimit(cnf.MaxBodySize); err != nil {
			log.Fatalf("ERROR: max_body_size: %+v\n", err)
		}
	}

	// send collected data on SIGTERM and exit
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-signals
		log.Printf("STOP signal\n") // log before cancel to keep log order
		cancel()
	}()

	if cnf.DumpCheckInterval >= 0 {
		dumper.Listen(sender, cnf.DumpCheckInterval)
	}

	log.Printf("Server starting on %s\n", cnf.Listen)
	err := srv.Start(ctx, cnf)
	if err != nil {
		log.Printf("Server error: %+v\n", err)
		SafeQuit(collect, sender)
		os.Exit(1)
	}
	log.Printf("Server stopped\n")
	SafeQuit(collect, sender)
}
