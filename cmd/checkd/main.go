// Command checkd is the first process of a check pod. It takes one task over
// TLS, runs the task's programs on the files that came with it, answers with
// what each one wrote, and refuses any other task.
package main

import (
	"crypto/tls"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/depthmark/ci-check/internal/checkd"
)

func main() {
	listen := flag.String("listen", ":7443", "address to take the task on")
	flag.Bool("once", true, "refuse a second task: the only mode there is")
	flag.Parse()
	if err := run(*listen); err != nil {
		log.Fatal("checkd: ", err)
	}
}

func run(listen string) error {
	if err := checkd.Hide(); err != nil {
		return fmt.Errorf("hiding this process: %w", err)
	}
	cert, fingerprint, err := checkd.Certificate()
	if err != nil {
		return err
	}
	// The checks service reads this line, the first of the log.
	fmt.Println(fingerprint)
	l, err := tls.Listen("tcp", listen, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13})
	if err != nil {
		return err
	}
	// The answer comes when the task ends, and the task has a timeout: a write
	// timeout here would cut a long one, and a read timeout cancels it.
	srv := &http.Server{
		Handler:           checkd.New("/work"),
		ReadHeaderTimeout: 5 * time.Second,
		// The readiness probe opens a connection each second, and says nothing.
		ErrorLog: log.New(io.Discard, "", 0),
	}
	return srv.Serve(l)
}
