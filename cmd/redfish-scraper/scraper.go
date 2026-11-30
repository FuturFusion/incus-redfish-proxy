package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/stmcginnis/gofish/schemas"
)

type redfishGetter interface {
	Get(path string) (*http.Response, error)
}

// responseStatusCode extracts the HTTP status code of a redfishGetter
// response, accommodating two different shapes of redfishGetter
// implementation: one that always returns the *http.Response and a nil error
// for non-2xx statuses (e.g. a plain http.Client), and gofish's APIClient,
// which instead returns a nil response and reports the status code through a
// wrapped *schemas.Error. ok is false if no HTTP status code could be
// determined, e.g. because err is a non-HTTP failure such as a network
// error.
func responseStatusCode(resp *http.Response, err error) (code int, ok bool) {
	if resp != nil {
		return resp.StatusCode, true
	}

	var redfishErr *schemas.Error
	if errors.As(err, &redfishErr) && redfishErr.HTTPReturnedStatusCode != 0 {
		return redfishErr.HTTPReturnedStatusCode, true
	}

	return 0, false
}

// reloginFunc establishes a fresh, authenticated redfishGetter. It is used to
// recover from a session that has expired or been closed server-side.
type reloginFunc func(ctx context.Context) (redfishGetter, error)

// Scraper crawls a Redfish endpoint, following every @odata.id reference it
// finds (recursively, anywhere in a response body, plus URIs in Link
// response headers) and writes each resource to root preserving the
// directory layout.
type Scraper struct {
	root        *os.Root
	base        *url.URL
	log         *slog.Logger
	sem         chan struct{}
	wg          sync.WaitGroup
	relogin     reloginFunc
	remember404 bool

	clientMu sync.RWMutex
	client   redfishGetter

	mu      sync.Mutex
	visited map[string]bool
	errs    []error
}

// NewScraper creates a Scraper that fetches resources through client and
// writes them to root. base identifies the scheme+host of the endpoint and
// is used to decide whether a discovered link stays on the same Redfish
// service. concurrency limits the number of in-flight GET requests; a value
// less than 1 is treated as 1. relogin, if non-nil, is invoked to obtain a
// fresh authenticated client whenever a request comes back with a 401,
// before the request is retried once. If remember404 is set, resources that
// return HTTP 404 are persisted as such and skipped on future scrapes,
// treating the 404 as a permanent error rather than retrying it forever.
func NewScraper(client redfishGetter, root *os.Root, base *url.URL, concurrency int, remember404 bool, log *slog.Logger, relogin reloginFunc) *Scraper {
	if concurrency < 1 {
		concurrency = 1
	}

	return &Scraper{
		client:      client,
		root:        root,
		base:        base,
		log:         log,
		sem:         make(chan struct{}, concurrency),
		relogin:     relogin,
		remember404: remember404,
		visited:     map[string]bool{},
	}
}

// Run crawls the endpoint starting at "/redfish/v1/" and blocks until the
// crawl is complete. It returns a combined error if any resource failed to
// fetch or store, but the crawl is best-effort: a single failure does not
// abort the rest of the crawl.
func (s *Scraper) Run(ctx context.Context) error {
	s.schedule(ctx, "/redfish/v1/")
	s.wg.Wait()

	if len(s.errs) == 0 {
		return nil
	}

	return scrapeErrors(s.errs)
}

// schedule marks path as visited and, if it was not already visited, spawns
// a goroutine to fetch and process it. Marking the path as visited before
// spawning the goroutine guarantees that every URL is scheduled at most
// once, which handles both cycles and deduplication.
func (s *Scraper) schedule(ctx context.Context, path string) {
	s.mu.Lock()
	already := s.visited[path]
	s.visited[path] = true
	s.mu.Unlock()

	if already {
		return
	}

	s.wg.Add(1)

	go s.visit(ctx, path)
}

func (s *Scraper) addErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.errs = append(s.errs, err)
}

func (s *Scraper) visit(ctx context.Context, path string) {
	defer s.wg.Done()

	select {
	case s.sem <- struct{}{}:
	case <-ctx.Done():
		return
	}

	defer func() { <-s.sem }()

	dir, err := resourceDir(path)
	if err != nil {
		s.log.ErrorContext(ctx, "refusing to process resource", slog.String("path", path), slog.Any("error", err))
		s.addErr(fmt.Errorf("refusing to process %q: %w", path, err))

		return
	}

	if s.remember404 {
		notFound, err := readNotFoundMarker(s.root, dir)
		if err != nil {
			s.log.DebugContext(ctx, "failed to read previous 404 marker, re-fetching", slog.String("path", path), slog.Any("error", err))
		} else if notFound {
			s.log.DebugContext(ctx, "skipping resource that previously returned 404", slog.String("path", path))

			return
		}
	}

	decoded, header, cached, err := readResource(s.root, dir)
	if err != nil {
		s.log.DebugContext(ctx, "failed to read previously scraped resource, re-fetching", slog.String("path", path), slog.Any("error", err))

		cached = false
	}

	if cached {
		s.log.DebugContext(ctx, "using previously scraped resource", slog.String("path", path))
	} else {
		s.log.DebugContext(ctx, "fetching resource", slog.String("path", path))

		resp, err := s.get(ctx, path)

		code, hasCode := responseStatusCode(resp, err)

		if hasCode && code == http.StatusNotFound && s.remember404 {
			err := writeNotFoundMarker(s.root, dir)
			if resp != nil {
				resp.Body.Close()
			}

			if err != nil {
				s.log.ErrorContext(ctx, "failed to persist 404 marker", slog.String("path", path), slog.Any("error", err))
				s.addErr(fmt.Errorf("failed to persist 404 marker for %q: %w", path, err))

				return
			}

			s.log.DebugContext(ctx, "resource not found, persisted marker", slog.String("path", path))

			return
		}

		if err != nil {
			s.log.ErrorContext(ctx, "failed to fetch resource", slog.String("path", path), slog.Any("error", err))
			s.addErr(fmt.Errorf("failed to fetch %q: %w", path, err))

			return
		}

		defer resp.Body.Close()

		if code < 200 || code >= 300 {
			s.log.ErrorContext(ctx, "resource returned non-2xx status", slog.String("path", path), slog.Int("status_code", code))
			s.addErr(fmt.Errorf("%q returned status %d", path, code))

			return
		}

		contentType := resp.Header.Get("Content-Type")
		if !strings.HasPrefix(contentType, "application/json") {
			s.log.DebugContext(ctx, "skipping non-JSON resource", slog.String("path", path), slog.String("content_type", contentType))

			return
		}

		err = json.NewDecoder(resp.Body).Decode(&decoded)
		if err != nil {
			s.log.ErrorContext(ctx, "failed to decode resource body", slog.String("path", path), slog.Any("error", err))
			s.addErr(fmt.Errorf("failed to decode body of %q: %w", path, err))

			return
		}

		header = resp.Header

		err = writeResource(s.root, dir, decoded, header)
		if err != nil {
			s.log.ErrorContext(ctx, "failed to write resource", slog.String("path", path), slog.Any("error", err))
			s.addErr(fmt.Errorf("failed to write %q: %w", path, err))

			return
		}
	}

	for _, child := range extractODataIDs(decoded) {
		s.scheduleIfSameEndpoint(ctx, child)
	}

	for _, child := range parseLinkHeader(header.Values("Link")) {
		s.scheduleIfSameEndpoint(ctx, child)
	}
}

// get fetches path through the current client. If the response is a 401, it
// is treated as a sign that the session has expired or been closed
// server-side: a fresh session is established via relogin and the request is
// retried exactly once. If relogin or the retried request also fails, that
// failure is returned to the caller as-is.
func (s *Scraper) get(ctx context.Context, path string) (*http.Response, error) {
	s.clientMu.RLock()
	client := s.client
	s.clientMu.RUnlock()

	resp, err := client.Get(path)

	code, ok := responseStatusCode(resp, err)
	if !ok || code != http.StatusUnauthorized || s.relogin == nil {
		return resp, err
	}

	if resp != nil {
		resp.Body.Close()
	}

	s.log.DebugContext(ctx, "refresh client")

	fresh, err := s.refreshClient(ctx, client)
	if err != nil {
		return nil, fmt.Errorf("session expired, re-login failed: %w", err)
	}

	return fresh.Get(path)
}

// refreshClient replaces stale with a freshly authenticated client obtained
// via relogin and returns it. If another goroutine has already refreshed the
// client since stale was read, that newer client is returned instead and
// relogin is not invoked again.
func (s *Scraper) refreshClient(ctx context.Context, stale redfishGetter) (redfishGetter, error) {
	s.clientMu.Lock()
	defer s.clientMu.Unlock()

	if s.client != stale {
		return s.client, nil
	}

	fresh, err := s.relogin(ctx)
	if err != nil {
		return nil, err
	}

	s.client = fresh

	return fresh, nil
}

func (s *Scraper) scheduleIfSameEndpoint(ctx context.Context, raw string) {
	path, ok := sameEndpoint(s.base, raw)
	if !ok {
		s.log.DebugContext(ctx, "skipping link to external host", slog.String("link", raw))

		return
	}

	s.schedule(ctx, path)
}
