// Command agent stands in, in the kind test, for what is not written yet:
// checkd in a check pod, and the checks service with its metrics. Started as
// checkd is, it listens on the same port. Run again inside its pod, it says
// what the pod can reach and how it is confined:
//
//	checkd dial <host:port>   "open", or why not
//	checkd dns <host:port>    the same for a DNS query over UDP
//	checkd cat <path>         a file as the pod sees it
//	checkd report <text>      with --metrics, what /metrics answers from now on
package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

// limit is how long a connection is given. A policy drops packets, so a
// blocked one times out and gets no answer.
const limit = 3 * time.Second

func main() {
	if len(os.Args) == 3 && !strings.HasPrefix(os.Args[1], "-") {
		fmt.Println(probe(os.Args[1], os.Args[2]))
		return
	}
	listen := flag.String("listen", ":7443", "address to accept connections on")
	metrics := flag.Bool("metrics", false, "serve /metrics on port 8080")
	flag.Bool("once", false, "accepted, as checkd does")
	flag.Parse()
	// A policy that comes into force after the pod starts would show here.
	go func() { log.Println("internet at start:", probe("dial", "1.1.1.1:443")) }()
	if *metrics {
		go serveMetrics()
	}
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	for {
		c, err := l.Accept()
		if err != nil {
			log.Fatal(err)
		}
		_ = c.Close()
	}
}

func serveMetrics() {
	var text atomic.Value
	text.Store("")
	http.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			body, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
			text.Store(string(body))
		}
		_, _ = io.WriteString(w, text.Load().(string))
	})
	srv := &http.Server{Addr: ":8080", ReadHeaderTimeout: limit}
	log.Fatal(srv.ListenAndServe())
}

func probe(what, target string) string {
	switch what {
	case "cat":
		data, err := os.ReadFile(target)
		if err != nil {
			return "error: " + err.Error()
		}
		return string(data)
	case "report":
		req, _ := http.NewRequest(http.MethodPut, "http://127.0.0.1:8080/metrics", strings.NewReader(target+"\n"))
		resp, err := (&http.Client{Timeout: limit}).Do(req)
		if err != nil {
			return "error: " + err.Error()
		}
		return resp.Status
	}
	network := map[string]string{"dial": "tcp", "dns": "udp"}[what]
	c, err := net.DialTimeout(network, target, limit)
	if err != nil {
		return "closed: " + err.Error()
	}
	defer func() { _ = c.Close() }()
	if what == "dns" {
		_ = c.SetDeadline(time.Now().Add(limit))
		// The name servers of the root: every resolver answers this query.
		_, _ = c.Write([]byte("\x12\x34\x01\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\x01"))
		if _, err := c.Read(make([]byte, 512)); err != nil {
			return "closed: " + err.Error()
		}
	}
	return "open"
}
