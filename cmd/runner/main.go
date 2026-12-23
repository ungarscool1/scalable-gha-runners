package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"sync/atomic"
	"time"

	"github.com/ungarscool1/scalable-gha-runners/internal/runnerapi"
)

const hookPrefix = "/aws/lambda-microvms/runtime/v1/"

var (
	functionDomain = regexp.MustCompile(`^[a-z0-9]+\.lambda-url\.[a-z0-9-]+\.on\.aws$`)
	ticketCode     = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

type worker struct {
	started atomic.Bool
	http    *http.Client
}

func main() {
	w := &worker{http: &http.Client{
		Timeout: 45 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+hookPrefix+"ready", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST "+hookPrefix+"run", w.run)
	server := &http.Server{
		Addr:              ":9000",
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
	}
	log.Fatal(server.ListenAndServe())
}

func (w *worker) run(res http.ResponseWriter, req *http.Request) {
	var hook struct {
		RunHookPayload string `json:"runHookPayload"`
	}
	var start runnerapi.Start
	body := http.MaxBytesReader(res, req.Body, 16<<10)
	if json.NewDecoder(body).Decode(&hook) != nil || json.Unmarshal([]byte(hook.RunHookPayload), &start) != nil || !validStart(start) {
		http.Error(res, "invalid initialization payload", http.StatusBadRequest)
		return
	}
	if w.started.CompareAndSwap(false, true) {
		go w.runJob(start)
	}
	res.WriteHeader(http.StatusOK)
}

func validStart(start runnerapi.Start) bool {
	endpoint, err := url.Parse(start.CallbackURL)
	return err == nil && endpoint.Scheme == "https" && endpoint.User == nil &&
		endpoint.Path == "" && endpoint.RawQuery == "" && endpoint.Fragment == "" &&
		functionDomain.MatchString(endpoint.Host) &&
		ticketCode.MatchString(start.Job) && ticketCode.MatchString(start.Value)
}

func (w *worker) runJob(start runnerapi.Start) {
	result := "bootstrap_failed"
	// A throttled Lambda (429) never ran the handler, so the ticket is intact and
	// the call can safely be repeated until the deadline.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	var cfg []byte
	var err error
	for {
		cfg, err = w.post(ctx, start.CallbackURL+"/bootstrap", start.Ticket)
		var status *statusError
		if err == nil || !errors.As(err, &status) || status.code != http.StatusTooManyRequests {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
			continue
		}
		break
	}
	cancel()
	if err != nil {
		log.Printf("runner bootstrap failed: %v", err)
	} else {
		cmd := exec.Command("/usr/local/bin/entrypoint.sh")
		cmd.Stdin = bytes.NewReader(cfg)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		result = "finished"
		if err := cmd.Run(); err != nil {
			log.Printf("runner process exited: %v", err)
			result = "runner_failed"
		}
	}

	completion := runnerapi.Completion{Ticket: start.Ticket, Result: result}
	ctx, cancel = context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for {
		if _, err := w.post(ctx, start.CallbackURL+"/complete", completion); err == nil {
			return
		}
		select {
		case <-ctx.Done():
			log.Print("completion callback timed out")
			return
		case <-time.After(2 * time.Second):
		}
	}
}

type statusError struct{ code int }

func (e *statusError) Error() string { return fmt.Sprintf("controller returned HTTP %d", e.code) }

func (w *worker) post(ctx context.Context, endpoint string, payload any) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return nil, &statusError{code: resp.StatusCode}
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}
