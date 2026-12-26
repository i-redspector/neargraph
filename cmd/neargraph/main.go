// Command neargraph runs a vector database as a server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/i-redspector/neargraph"
	"github.com/i-redspector/neargraph/internal/server"
)

const usage = `neargraph is a vector database.

	neargraph serve    answer requests over HTTP
	neargraph bench    measure speed and accuracy

"neargraph serve -h" lists the flags of a command.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch args := os.Args[2:]; os.Args[1] {
	case "serve":
		err = serve(args)
	case "bench":
		err = bench(args)
	case "help", "-h", "-help", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "neargraph:", err)
		os.Exit(1)
	}
}

func serve(args []string) error {
	flags := flag.NewFlagSet("serve", flag.ExitOnError)
	dir := flags.String("dir", "neargraph-data", "`directory` of the database, created if needed")
	listen := flags.String("listen", "127.0.0.1:7700", "`address` to listen on. There are no passwords and no TLS, so everyone who can connect can change everything.")
	flags.Parse(args)
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}

	start := time.Now()
	db, err := neargraph.Open(*dir, nil)
	if err != nil {
		return err
	}
	defer db.Close()
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	addr := l.Addr().(*net.TCPAddr)
	slog.Info("ready", "address", "http://"+addr.String(), "collections", len(db.Collections()), "time", time.Since(start).Round(time.Millisecond))

	s := &http.Server{
		Handler:           server.New(db, addr.IP.IsLoopback()),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       5 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan error, 1)
	go func() {
		<-ctx.Done()
		stop() // a second signal ends the program at once
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		done <- s.Shutdown(ctx)
	}()
	if err := s.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return errors.Join(<-done, db.Close())
}
