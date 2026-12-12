// Command mockupstream is the offline adversarial upstream simulator used by
// the containerized integration suites.
//
// It speaks the vendor wire contracts shaper talks to (Anthropic Messages,
// OpenAI Responses, Gemini GenerateContent, Gemini Interactions, and OpenAI
// Chat Completions) with strict, profile-specific request validation, and
// exposes a control API the test driver uses to script turns and to inspect
// exactly what the proxy sent. Every profile is mounted under /p/<profile>, so
// one simulator process backs every upstream a suite needs.
//
// It deliberately imports no package of the product module: its request
// validation is written against published vendor contracts with independent
// encoding/json decoding, so a misunderstanding shared by the proxy and its
// tests cannot pass silently.
package main

import (
	"flag"
	"log"
	"net/http"
	"time"
)

func main() {
	listen := flag.String("listen", ":18080", "upstream listen address")
	control := flag.String("control", ":18081", "control API listen address")
	flag.Parse()

	sim := newSimulator()

	upstreamServer := &http.Server{
		Addr:              *listen,
		Handler:           http.HandlerFunc(sim.serveUpstream),
		ReadHeaderTimeout: 10 * time.Second,
	}
	controlServer := &http.Server{
		Addr:              *control,
		Handler:           http.HandlerFunc(sim.serveControl),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("mockupstream control listening on %s", *control)
		if err := controlServer.ListenAndServe(); err != nil {
			log.Fatalf("control server: %v", err)
		}
	}()

	log.Printf("mockupstream upstream listening on %s (%d profiles)", *listen, len(profiles))
	if err := upstreamServer.ListenAndServe(); err != nil {
		log.Fatalf("upstream server: %v", err)
	}
}
