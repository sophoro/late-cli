package main

// jev-gateway: a local stand-in for the System One decisions endpoint.
// late points compaction at it with
//
//	JEV_API=gateway  JEV_GATEWAY_URL=http://127.0.0.1:8788/v1/systemone
//	JEV_GATEWAY_API_KEY=<whatever --api-key expects, or any value if unset>
//
// and the shim answers late's decision batches with a local chat model
// (--mode logprob: constrained yes/no with a token-logprob softmax;
// --mode json: self-reported 0-100 confidence) or without any model at
// all (--mode static: every noul 0.5, every choice the alphabetically-
// first option — enough for wiring checks and late's -check-compaction,
// which pins its gate threshold at 1.0).

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:8788", "address to bind (loopback default; exposing further needs a real --api-key)")
	mode := flag.String("mode", "logprob", "answerer mode: logprob (yes/no token softmax, llama.cpp/vLLM), json (self-reported 0-100 confidence), static (no model: 0.5 / first option)")
	chatURL := flag.String("chat-url", "http://127.0.0.1:8080/v1", "OpenAI-compatible base URL of the local chat server")
	chatModel := flag.String("chat-model", "", "model name the chat server serves (required for --mode logprob|json)")
	chatAPIKey := flag.String("chat-api-key", os.Getenv("CHAT_API_KEY"), "optional bearer token sent to --chat-url (defaults to $CHAT_API_KEY)")
	batchJSON := flag.Bool("batch-json", false, "when --mode json, batch each decisions request into one cache-aware template-catalog call")
	maxConcurrency := flag.Int("max-concurrency", 4, "simultaneous chat calls per decisions request")
	maxRequests := flag.Int("max-requests", 16, "simultaneous decisions requests before answering 429 + Retry-After")
	deadline := flag.Duration("deadline", 25*time.Second, "end-to-end budget per decisions request (keep under late's 30s attempt timeout); unanswered keys are dropped on expiry")
	apiKey := flag.String("api-key", "", "required bearer token (empty = accept any, loopback default)")
	maxItemTokens := flag.Int("max-item-tokens", 24000, "items estimated larger than this are skipped (answers omitted; 0 disables)")
	logPrompts := flag.Bool("log-prompts", false, "verbose per-unit logging (refs and question instructions only — item text is never logged)")
	flag.Parse()

	// late's client abandons an attempt at 30 s and retries — a shim
	// deadline at or past that boundary only converts a partial answer
	// into a wasted round trip. Clamp with a loud warning.
	if *deadline >= 30*time.Second || *deadline <= 0 {
		log.Printf("jev-gateway: --deadline %v is outside late's 30s per-attempt timeout; clamping to 25s", *deadline)
		*deadline = 25 * time.Second
	}

	var answerer Answerer
	switch *mode {
	case "static":
		answerer = StaticAnswerer{}
	case "logprob", "json":
		if *batchJSON && *mode != "json" {
			log.Printf("jev-gateway: --batch-json only applies to --mode json (ignoring in %q mode)", *mode)
		}
		a, err := newChatAnswerer(chatConfig{
			BaseURL:   *chatURL,
			Model:     *chatModel,
			APIKey:    *chatAPIKey,
			JSON:      *mode == "json",
			BatchJSON: *batchJSON && *mode == "json",
		})
		if err != nil {
			log.Fatalf("jev-gateway: %v", err)
		}
		answerer = a
		go a.ProbeLogprobs()
	default:
		log.Fatalf("jev-gateway: unknown --mode %q (logprob, json, static)", *mode)
	}

	gw := NewGateway(ServerConfig{
		APIKey:         *apiKey,
		MaxItemTokens:  *maxItemTokens,
		Deadline:       *deadline,
		MaxConcurrency: *maxConcurrency,
		MaxRequests:    *maxRequests,
		LogPrompts:     *logPrompts,
	}, answerer)

	srv := &http.Server{
		Addr:              *listen,
		Handler:           gw,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      60 * time.Second,
	}
	log.Printf("jev-gateway: listening on %s mode=%s chat=%s model=%q deadline=%s",
		*listen, *mode, *chatURL, *chatModel, *deadline)
	if err := srv.ListenAndServe(); err != nil {
		fmt.Fprintln(log.Writer(), err)
	}
}
