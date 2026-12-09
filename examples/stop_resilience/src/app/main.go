// Command app is the single service of examples/stop_resilience.
package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"
)

const service = "app"

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "listen address")
	tag := flag.String("tag", "", "invocation tag (fs::hash)")
	flag.Parse()

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "hello from examples/stop_resilience\nservice=%s\ntag=%s\naddr=%s\n",
			service, *tag, *addr)
	})
	srv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	fmt.Printf("%s: listening on %s (tag=%s)\n", service, *addr, *tag)
	if err := srv.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, service+":", err)
		os.Exit(1)
	}
}
