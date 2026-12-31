package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Zbot21/AGE/pkg/studio"
)

const defaultCacheBudget = "512M"

func studioCmd(args []string, _ io.Reader, out, errOut io.Writer) (err error) {
	fs := flag.NewFlagSet("studio", flag.ContinueOnError)
	var opts studio.Options
	fs.StringVar(&opts.Addr, "addr", "127.0.0.1:8090", "")
	budget := fs.String("cache-budget", defaultCacheBudget, "")
	fs.BoolVar(&opts.Follow, "follow", false, "")
	fs.StringVar(&opts.DMURL, "dm-http", "", "")
	fs.StringVar(&opts.DMToken, "dm-token", "", "")
	fs.StringVar(&opts.Compare, "compare", "", "")
	fs.StringVar(&opts.ViewportsDir, "viewports-dir", "", "")
	if opts.Save, err = parse(fs, args, "save file"); err != nil {
		return err
	}
	if opts.CacheBudgetBytes, err = parseSize(*budget); err != nil {
		return usagef("--cache-budget: %v", err)
	}
	if (opts.DMURL == "") != (opts.DMToken == "") {
		return usagef("--dm-http and --dm-token go together")
	}
	if given(fs, "compare") && opts.Compare == "" {
		return usagef("--compare needs a save file")
	}
	l, err := net.Listen("tcp", opts.Addr) // before an index is made of a large save file
	if err != nil {
		return err
	}
	defer l.Close()
	s, err := studio.New(opts)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.Close()) }()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }} // ends the live streams
	if s.Exposed() {
		fmt.Fprintln(errOut, "warning: other machines can reach this address, and with it every hidden role and private thought of the run")
		if opts.DMToken != "" {
			fmt.Fprintln(errOut, "warning: they can also act as the dm")
		}
	}
	host, port, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		return err
	}
	if asked, _, _ := net.SplitHostPort(opts.Addr); asked != "" { // the name and not what it stands for
		host = asked
	}
	fmt.Fprintf(out, "AGE Studio: http://%s\n", net.JoinHostPort(host, port))
	served := make(chan error, 1)
	go func() { served <- srv.Serve(l) }()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	patience, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(patience); err != nil {
		srv.Close() // whoever is left, such as an action that waits for the others
	}
	return nil
}

// parseSize reads a number of bytes such as 512M or 2G.
func parseSize(s string) (int64, error) {
	digits := strings.TrimRight(strings.ToUpper(s), "IB") // MiB and MB mean the same here
	shift := 0
	if n := len(digits); n > 0 {
		if i := strings.IndexByte("KMGT", digits[n-1]); i >= 0 {
			digits, shift = digits[:n-1], 10*(i+1)
		}
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || n <= 0 || n > math.MaxInt64>>shift {
		return 0, fmt.Errorf("%q is not a size like 512M or 2G", s)
	}
	return n << shift, nil
}
