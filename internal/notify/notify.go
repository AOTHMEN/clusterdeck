// Package notify sends notifications to chat tools and webhooks: a cluster turning Degraded or recovering, a
// management cluster unreachable, certificates about to expire, and optionally every change of the audit journal.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Severities.
const (
	Info     = "info"
	Warning  = "warning"
	Critical = "critical"
)

// Categories of events, chosen with NOTIFY_EVENTS.
const (
	CatHealth       = "health"       // clusters Degraded / recovered, management clusters unreachable / back
	CatCertificates = "certificates" // control-plane certificates expiring
	CatAudit        = "audit"        // every change recorded in the audit journal (not the sign-ins)
)

// Event is one notification.
type Event struct {
	Kind       string    `json:"kind"` // cluster.degraded, cluster.recovered, management.unreachable, …
	Category   string    `json:"category"`
	Severity   string    `json:"severity"`
	Title      string    `json:"title"`
	Text       string    `json:"text,omitempty"`
	Management string    `json:"management,omitempty"`
	Env        string    `json:"env,omitempty"`
	Namespace  string    `json:"namespace,omitempty"`
	Cluster    string    `json:"cluster,omitempty"`
	Link       string    `json:"link,omitempty"`
	Time       time.Time `json:"time"`
}

// Sink delivers events somewhere.
type Sink interface {
	Name() string // e.g. "Slack (hooks.slack.com)": never the full URL, which is a secret
	Send(ctx context.Context, c *http.Client, e Event) error
}

// Delivery: the last attempt of a sink, shown to hub administrators.
type Delivery struct {
	Sink  string    `json:"sink"`
	Kind  string    `json:"kind"`
	Time  time.Time `json:"time"`
	Error string    `json:"error,omitempty"`
}

// Notifier queues events and delivers them to its sinks in the background.
type Notifier struct {
	sinks      []Sink
	categories map[string]bool
	consoleURL string
	client     *http.Client
	queue      chan Event

	mu   sync.Mutex
	last map[string]Delivery
}

// Config of a notifier.
type Config struct {
	Sinks      []Sink
	Categories []string // default: health, certificates
	ConsoleURL string   // base URL of the console, for the links ("https://capi.example.com")
	Client     *http.Client
}

// FromEnv reads NOTIFY_WEBHOOK_URL, NOTIFY_SLACK_WEBHOOK_URL, NOTIFY_TEAMS_WEBHOOK_URL, NOTIFY_EVENTS and
// CONSOLE_URL. Returns nil when no destination is configured.
func FromEnv() (*Notifier, error) {
	var sinks []Sink
	for _, d := range []struct {
		env  string
		make func(string) Sink
	}{
		{"NOTIFY_WEBHOOK_URL", func(u string) Sink { return &Webhook{URL: u} }},
		{"NOTIFY_SLACK_WEBHOOK_URL", func(u string) Sink { return &Slack{URL: u} }},
		{"NOTIFY_TEAMS_WEBHOOK_URL", func(u string) Sink { return &Teams{URL: u} }},
	} {
		for _, raw := range strings.Split(os.Getenv(d.env), ",") {
			if raw = strings.TrimSpace(raw); raw == "" {
				continue
			}
			if p, err := url.Parse(raw); err != nil || (p.Scheme != "https" && p.Scheme != "http") || p.Host == "" {
				return nil, fmt.Errorf("%s: not an http(s) URL", d.env) // never echo the URL: it is a secret
			}
			sinks = append(sinks, d.make(raw))
		}
	}
	if len(sinks) == 0 {
		return nil, nil
	}
	var cats []string
	for _, c := range strings.Split(os.Getenv("NOTIFY_EVENTS"), ",") {
		if c = strings.ToLower(strings.TrimSpace(c)); c != "" {
			if c != CatHealth && c != CatCertificates && c != CatAudit && c != CatCapacity && c != CatSchedule {
				return nil, fmt.Errorf("NOTIFY_EVENTS: unknown category %q (health, certificates, schedule, capacity, audit)", c)
			}
			cats = append(cats, c)
		}
	}
	return New(Config{Sinks: sinks, Categories: cats, ConsoleURL: os.Getenv("CONSOLE_URL")}), nil
}

// New starts a notifier.
func New(c Config) *Notifier {
	if len(c.Categories) == 0 {
		c.Categories = []string{CatHealth, CatCertificates, CatSchedule}
	}
	if c.Client == nil {
		c.Client = &http.Client{Timeout: 15 * time.Second}
	}
	n := &Notifier{sinks: c.Sinks, categories: map[string]bool{}, consoleURL: strings.TrimSuffix(c.ConsoleURL, "/"),
		client: c.Client, queue: make(chan Event, 500), last: map[string]Delivery{}}
	for _, cat := range c.Categories {
		n.categories[cat] = true
	}
	go n.run()
	return n
}

// Wants tells whether a category is notified.
func (n *Notifier) Wants(category string) bool { return n != nil && n.categories[category] }

// Notify queues an event of a wanted category (never blocks: a full queue drops it, with a log line).
func (n *Notifier) Notify(e Event) {
	if !n.Wants(e.Category) {
		return
	}
	n.enqueue(e)
}

// Test sends a test event to every sink, whatever the categories.
func (n *Notifier) Test(user string) {
	n.enqueue(Event{Kind: "test", Category: "test", Severity: Info, Title: "Test notification from the CAPI Console",
		Text: "Sent by " + user + ". If you read this, the notifications reach this channel."})
}

func (n *Notifier) enqueue(e Event) {
	if n == nil {
		return
	}
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	if e.Link == "" && n.consoleURL != "" {
		switch {
		case e.Cluster != "":
			e.Link = fmt.Sprintf("%s/#/m/%s/clusters/%s/%s", n.consoleURL, url.PathEscape(e.Management), url.PathEscape(e.Namespace), url.PathEscape(e.Cluster))
		case e.Management != "":
			e.Link = n.consoleURL + "/#/managements/" + url.PathEscape(e.Management)
		default:
			e.Link = n.consoleURL + "/"
		}
	}
	select {
	case n.queue <- e:
	default:
		log.Printf("notify: queue full, %s dropped: %s", e.Kind, e.Title)
	}
}

func (n *Notifier) run() {
	for e := range n.queue {
		for _, s := range n.sinks {
			var err error
			for attempt := range 3 {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				err = s.Send(ctx, n.client, e)
				cancel()
				if err == nil {
					break
				}
				time.Sleep(time.Duration(2<<attempt) * time.Second)
			}
			d := Delivery{Sink: s.Name(), Kind: e.Kind, Time: time.Now().UTC()}
			if err != nil {
				d.Error = err.Error()
				log.Printf("notify: %s: %s not delivered: %v", s.Name(), e.Kind, err)
			}
			n.mu.Lock()
			n.last[s.Name()] = d
			n.mu.Unlock()
		}
	}
}

// Status describes the notifier for hub administrators: destinations (no URL), categories, last deliveries.
type Status struct {
	Enabled    bool       `json:"enabled"`
	Sinks      []string   `json:"sinks"`
	Categories []string   `json:"categories"`
	Last       []Delivery `json:"last"`
}

func (n *Notifier) Status() Status {
	if n == nil {
		return Status{Sinks: []string{}, Categories: []string{}, Last: []Delivery{}}
	}
	st := Status{Enabled: true, Sinks: []string{}, Categories: []string{}, Last: []Delivery{}}
	for _, s := range n.sinks {
		st.Sinks = append(st.Sinks, s.Name())
	}
	for _, c := range []string{CatHealth, CatCertificates, CatSchedule, CatCapacity, CatAudit} {
		if n.categories[c] {
			st.Categories = append(st.Categories, c)
		}
	}
	n.mu.Lock()
	for _, s := range n.sinks {
		if d, ok := n.last[s.Name()]; ok {
			st.Last = append(st.Last, d)
		}
	}
	n.mu.Unlock()
	return st
}

// ---------------- sinks ----------------

func host(raw string) string {
	if p, err := url.Parse(raw); err == nil {
		return p.Host
	}
	return "?"
}

func post(ctx context.Context, c *http.Client, url string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "capi-console")
	resp, err := c.Do(req)
	if err != nil {
		// The error of the HTTP client contains the URL, a secret: keep the host only.
		return fmt.Errorf("POST to %s failed", host(url))
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s answered %s", host(url), resp.Status)
	}
	return nil
}

var icons = map[string]string{Info: "ℹ️", Warning: "⚠️", Critical: "🔴"}

// Webhook posts the event as JSON (fields of Event).
type Webhook struct{ URL string }

func (w *Webhook) Name() string { return "Webhook (" + host(w.URL) + ")" }
func (w *Webhook) Send(ctx context.Context, c *http.Client, e Event) error {
	return post(ctx, c, w.URL, e)
}

// Slack posts to an incoming webhook.
type Slack struct{ URL string }

func (s *Slack) Name() string { return "Slack (" + host(s.URL) + ")" }
func (s *Slack) Send(ctx context.Context, c *http.Client, e Event) error {
	text := fmt.Sprintf("%s *%s*", icons[e.Severity], e.Title)
	if e.Text != "" {
		text += "\n" + e.Text
	}
	if e.Link != "" {
		text += fmt.Sprintf("\n<%s|Open in the CAPI Console>", e.Link)
	}
	return post(ctx, c, s.URL, map[string]any{"text": text})
}

// Teams posts an Adaptive Card to a Teams workflow ("When a Teams webhook request is received").
type Teams struct{ URL string }

func (t *Teams) Name() string { return "Teams (" + host(t.URL) + ")" }
func (t *Teams) Send(ctx context.Context, c *http.Client, e Event) error {
	color := map[string]string{Info: "Accent", Warning: "Warning", Critical: "Attention"}[e.Severity]
	body := []any{
		map[string]any{"type": "TextBlock", "text": icons[e.Severity] + " " + e.Title, "weight": "Bolder", "size": "Medium", "color": color, "wrap": true},
	}
	if e.Text != "" {
		body = append(body, map[string]any{"type": "TextBlock", "text": e.Text, "wrap": true})
	}
	card := map[string]any{"$schema": "http://adaptivecards.io/schemas/adaptive-card.json", "type": "AdaptiveCard", "version": "1.4", "body": body}
	if e.Link != "" {
		card["actions"] = []any{map[string]any{"type": "Action.OpenUrl", "title": "Open in the CAPI Console", "url": e.Link}}
	}
	return post(ctx, c, t.URL, map[string]any{"type": "message",
		"attachments": []any{map[string]any{"contentType": "application/vnd.microsoft.card.adaptive", "content": card}}})
}
