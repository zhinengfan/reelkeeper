package events

import (
	"fmt"
	"net/url"
	"os"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/zhinengfan/reelkeeper/internal/config"
)

// SubscribersFromHooks flattens a hooks.yaml document loaded by
// config.LoadHooks into the subscription list the Dispatcher understands.
//
// Hook point groups (on_available, on_watching) are documentation for humans;
// routing is decided solely by each subscription's events list. Flattening
// them here means a change of grouping never changes delivery behaviour.
func SubscribersFromHooks(hooks *config.Hooks) []Subscriber {
	if hooks == nil {
		return nil
	}
	var subs []Subscriber
	seen := make(map[string]struct{})
	add := func(list []config.HookSubscription) {
		for _, hook := range list {
			subs = appendUniqueSubscriber(subs, seen, Subscriber{
				URL:    strings.TrimSpace(hook.URL),
				Events: append([]string(nil), hook.Events...),
			})
		}
	}
	add(hooks.Subscriptions.OnAvailable)
	add(hooks.Subscriptions.OnWatching)
	return subs
}

// LoadSubscribers reads hooks.yaml and returns every subscription from every
// on_* group.
//
// This loader is group-agnostic on purpose: yaml.v3 silently ignores keys that
// are not in a struct, and config.HookSet currently models only on_available
// and on_watching. Reading the document as a map keeps the documented
// `on_any` wildcard group usable without widening the
// config contract here. ${VAR} expansion matches config.LoadHooks.
func LoadSubscribers(path string) ([]Subscriber, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("load hooks %q: %w", path, err)
	}

	var doc struct {
		Hooks map[string][]Subscriber `yaml:"hooks"`
	}
	expanded := config.ExpandEnv(string(raw))
	if err := yaml.Unmarshal([]byte(expanded), &doc); err != nil {
		return nil, fmt.Errorf("load hooks %q: parse YAML: %w", path, err)
	}

	groups := make([]string, 0, len(doc.Hooks))
	for group := range doc.Hooks {
		groups = append(groups, group)
	}
	sort.Strings(groups) // Deterministic order for logs and tests.

	var subs []Subscriber
	seen := make(map[string]struct{})
	for _, group := range groups {
		for i, sub := range doc.Hooks[group] {
			sub.URL = strings.TrimSpace(sub.URL)
			if err := validateSubscriber(sub); err != nil {
				return nil, fmt.Errorf("load hooks %q: %s[%d]: %w", path, group, i, err)
			}
			subs = appendUniqueSubscriber(subs, seen, sub)
		}
	}
	return subs, nil
}

// appendUniqueSubscriber drops exact duplicates, e.g. the same URL with the
// same event list under both on_available and on_any. Without this a wildcard
// subscriber that appears twice would receive every event twice.
func appendUniqueSubscriber(subs []Subscriber, seen map[string]struct{}, sub Subscriber) []Subscriber {
	if sub.URL == "" {
		return subs // An unset URL is not deliverable; skip it.
	}
	key := sub.URL + "\x00" + strings.Join(sub.Events, "\x00")
	if _, duplicate := seen[key]; duplicate {
		return subs
	}
	seen[key] = struct{}{}
	return append(subs, sub)
}

// validateSubscriber rejects entries that would fail on every delivery.
func validateSubscriber(sub Subscriber) error {
	parsed, err := url.Parse(sub.URL)
	if err != nil {
		return fmt.Errorf("url %q: %w", sub.URL, err)
	}
	if sub.URL == "" {
		return fmt.Errorf("url is required")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("url %q: scheme must be http or https", sub.URL)
	}
	if parsed.Host == "" {
		return fmt.Errorf("url %q: missing host", sub.URL)
	}
	for _, pattern := range sub.Events {
		if strings.TrimSpace(pattern) == "" {
			return fmt.Errorf("events contains an empty pattern; use \"*\" for all topics")
		}
	}
	return nil
}
