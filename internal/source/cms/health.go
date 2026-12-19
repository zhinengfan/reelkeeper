package cms

import (
	"net"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// Purpose distinguishes why the caller needs a CMS API answer. A client with
// no explicit purpose uses the background quota and health state.
type Purpose string

const (
	PurposePlayback   Purpose = "playback"
	PurposeBackground Purpose = "background"
)

const (
	endpointCooldownBase = 30 * time.Second
	endpointCooldownMax  = 5 * time.Minute

	maxEndpointStatesPerSite = 16
	maxQueryCooldownEntries  = 16

	// Keep one of the two API slots available to playback even during an
	// automation round. These are physical endpoint limits, not per-client limits.
	maxEndpointRequests   = 2
	maxBackgroundRequests = 1
	// There is only one shared egress probe. Give playback first access, then
	// let automation recover the endpoint even when nobody is watching.
	egressPlaybackWindow = time.Second
)

type AttemptAction string

const (
	ActionRequest   AttemptAction = "request"
	ActionCooldown  AttemptAction = "cooldown_skip"
	ActionProbeBusy AttemptAction = "probe_in_flight"
	ActionQuota     AttemptAction = "quota_skip"
)

type cooldownScope string

const (
	scopeEndpoint cooldownScope = "endpoint"
	scopeQuery    cooldownScope = "query"
	scopeEgress   cooldownScope = "egress"
)

// EndpointObservation describes one API request or admission refusal. API and
// Referer are for in-process callers. Events use the credential-free tokens.
type EndpointObservation struct {
	Site, API, Referer string
	Token, Egress      string
	EntryEgress        string
	SharedID           bool
	Purpose            Purpose
	Action             AttemptAction
	CooldownScope      string
	NextProbeAt        time.Time
	SoftProbeAt        time.Time
	QueryProbeAt       time.Time
	// EgressProbeAt is the shared gate's first eligible time (for playback).
	// A zero value with an Egress token means the shared gate is open.
	EgressProbeAt                time.Time
	BackgroundEgressProbeAt      time.Time
	EntryEgressProbeAt           time.Time
	EntryBackgroundEgressProbeAt time.Time

	OK               bool
	Cooling          bool
	CoolingUntil     time.Time
	Failures         int
	Stage            Stage
	Kind             ErrorKind
	Error            string
	IDSpaceRevoked   bool
	LastFailureAt    time.Time
	LastSuccessAt    time.Time
	ObservedAt       time.Time
	ObservationOrder int64
}

type circuit struct {
	failures int
	until    time.Time
	epoch    uint64
	kind     ErrorKind
}

func (c *circuit) fail(now time.Time, kind ErrorKind) {
	c.failures++
	delay := endpointCooldownBase
	for i := 1; i < c.failures && delay < endpointCooldownMax; i++ {
		delay *= 2
	}
	c.until = now.Add(min(delay, endpointCooldownMax))
	c.epoch++
	c.kind = kind
}

func (c *circuit) clear() {
	c.failures = 0
	c.until = time.Time{}
	c.epoch++
	c.kind = ""
}

type queryKey struct {
	stage Stage
	what  string
}

type purposeHealth struct {
	observation EndpointObservation
	lastQuery   queryKey
	lastEgress  string
	soft        circuit
	queries     map[queryKey]*circuit
	probe       *apiAttempt
}

type endpointState struct {
	purposes map[Purpose]*purposeHealth
	active   int
	seenAt   time.Time
}

type idSpaceKey struct {
	site, api string
}

type egressState struct {
	hard       circuit
	probe      *egressAttempt
	active     int
	background int
	slotChange chan struct{}
}

func (s *egressState) due(purpose Purpose) time.Time {
	if s == nil || s.hard.until.IsZero() {
		return time.Time{}
	}
	if purpose == PurposeBackground {
		return s.hard.until.Add(egressPlaybackWindow)
	}
	return s.hard.until
}

// physicalEndpointKey groups different site keys, Referers and credential
// queries for the same API address. Soft health and vod_id evidence still use
// the configured site/API identity.
func physicalEndpointKey(api string) string {
	u, err := url.Parse(api)
	if err != nil {
		return api
	}
	scheme := strings.ToLower(u.Scheme)
	host, port := strings.ToLower(u.Hostname()), u.Port()
	if port != "" && !(scheme == "http" && port == "80" || scheme == "https" && port == "443") {
		host = net.JoinHostPort(host, port)
	}
	path := normalizeEscapedPath(u.EscapedPath())
	if path == "" {
		path = "/"
	}
	return scheme + "://" + host + path
}

// PhysicalEndpointToken returns the credential-free identifier used by shared
// concurrency and hard-cooldown gates for an API address.
func PhysicalEndpointToken(api string) string {
	if strings.TrimSpace(api) == "" {
		return ""
	}
	return endpointID(physicalEndpointKey(api))
}

// normalizeEscapedPath canonicalizes escaped unreserved bytes while retaining
// escaped reserved bytes, whose encoded form has different path semantics.
func normalizeEscapedPath(path string) string {
	const hex = "0123456789ABCDEF"
	out := make([]byte, 0, len(path))
	for i := 0; i < len(path); i++ {
		if path[i] != '%' || i+2 >= len(path) {
			out = append(out, path[i])
			continue
		}
		hi, lo := fromHex(path[i+1]), fromHex(path[i+2])
		if hi < 0 || lo < 0 {
			out = append(out, path[i])
			continue
		}
		value := byte(hi<<4 | lo)
		if isUnreserved(value) {
			out = append(out, value)
		} else {
			out = append(out, '%', hex[value>>4], hex[value&0x0f])
		}
		i += 2
	}
	return string(out)
}

func fromHex(value byte) int {
	switch {
	case value >= '0' && value <= '9':
		return int(value - '0')
	case value >= 'a' && value <= 'f':
		return int(value-'a') + 10
	case value >= 'A' && value <= 'F':
		return int(value-'A') + 10
	default:
		return -1
	}
}

func isUnreserved(value byte) bool {
	return value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' ||
		value >= '0' && value <= '9' || strings.ContainsRune("-._~", rune(value))
}

type endpointUse int

const (
	useAnyEndpoint endpointUse = iota
	useSharedIDEndpoints
)

type apiCall struct {
	site    string
	purpose Purpose
	use     endpointUse
	query   queryKey
}

type apiAttempt struct {
	call     apiCall
	siteGate *siteAttempt
	endpoint Endpoint
	state    *endpointState
	health   *purposeHealth
	egress   *egressAttempt
	// A request started before another attempt changed a circuit cannot clear
	// the new cooldown. Probe slots also require exact ownership to be released.
	softEpoch, queryEpoch uint64
	query                 *circuit
}

type egressAttempt struct {
	key        string
	state      *egressState
	epoch      uint64
	retryAfter time.Time
}

type admissionBlock struct {
	action     AttemptAction
	scope      cooldownScope
	kind       ErrorKind
	until      time.Time
	slotChange <-chan struct{}
}

func (b *admissionBlock) pause(scope cooldownScope, kind ErrorKind, due, now time.Time) {
	if due.After(now) && due.After(b.until) {
		*b = admissionBlock{action: ActionCooldown, scope: scope, kind: kind, until: due}
	}
}

type healthRegistry struct {
	mu    sync.Mutex
	now   func() time.Time
	sites map[string]map[string]*endpointState
	// Revocation applies across purposes for the lifetime of the configured
	// site, even after its transient health observations are evicted.
	revokedIDs           map[idSpaceKey]struct{}
	egress               map[string]*egressState
	lastObservationOrder int64
}

// Sequence observations under the same lock as the state they describe.
// The wall-time seed lets readers also compare rows across server restarts.
func (r *healthRegistry) orderLocked(obs *EndpointObservation) {
	r.lastObservationOrder = max(time.Now().UnixNano(), r.lastObservationOrder+1)
	obs.ObservationOrder = r.lastObservationOrder
}

var endpointHealth = &healthRegistry{
	now:        time.Now,
	sites:      make(map[string]map[string]*endpointState),
	revokedIDs: make(map[idSpaceKey]struct{}),
	egress:     make(map[string]*egressState),
}

var (
	healthObserverMu sync.Mutex
	healthObserver   func(EndpointObservation)
)

// SetHealthObserver installs a callback for cooldown transitions and admission
// refusals. It runs outside the registry lock and must return promptly.
func SetHealthObserver(fn func(EndpointObservation)) (previous func(EndpointObservation)) {
	healthObserverMu.Lock()
	defer healthObserverMu.Unlock()
	previous = healthObserver
	healthObserver = fn
	return previous
}

func notifyEndpointObservation(obs EndpointObservation) {
	healthObserverMu.Lock()
	fn := healthObserver
	healthObserverMu.Unlock()
	if fn != nil {
		fn(obs)
	}
}

// begin checks eligibility, cooldowns, probe ownership and the physical
// request budget under the same lock. A stale failover plan cannot bypass them.
func (r *healthRegistry) begin(call apiCall, ep Endpoint) (*apiAttempt, admissionBlock) {
	r.mu.Lock()
	defer r.mu.Unlock()

	state := r.sites[call.site][ep.API]
	if call.use == useSharedIDEndpoints && (!ep.SharedID || r.idRevokedLocked(call.site, ep.API)) {
		return nil, admissionBlock{}
	}

	now := r.now()
	egressKey := physicalEndpointKey(ep.API)
	var health *purposeHealth
	if state != nil {
		health = state.purposes[call.purpose]
	}
	var query *circuit
	block := r.egressBlockLocked(egressKey, call.purpose, now)
	if health != nil {
		block.pause(scopeEndpoint, health.soft.kind, health.soft.until, now)
		query = health.queries[call.query]
		if query != nil {
			block.pause(scopeQuery, query.kind, query.until, now)
		}
	}
	if block.action == ActionCooldown || block.action == ActionProbeBusy {
		return nil, block
	}
	purposeProbe := query != nil || health != nil && !health.soft.until.IsZero()
	if purposeProbe && health.probe != nil {
		if query != nil && query.until.After(health.soft.until) {
			return nil, admissionBlock{action: ActionProbeBusy, scope: scopeQuery, kind: query.kind, until: query.until}
		}
		return nil, admissionBlock{action: ActionProbeBusy, scope: scopeEndpoint, kind: health.soft.kind, until: health.soft.until}
	}
	if block.action != "" {
		return nil, block
	}

	if state == nil {
		state = r.stateLocked(call.site, ep.API)
	}
	if health == nil {
		health = &purposeHealth{}
		state.purposes[call.purpose] = health
	}
	attempt := &apiAttempt{
		call: call, endpoint: ep, state: state, health: health, softEpoch: health.soft.epoch, query: query,
	}
	if query != nil {
		attempt.queryEpoch = query.epoch
	}
	attempt.egress = r.takeEgressLocked(egressKey, call.purpose)
	if purposeProbe {
		health.probe = attempt
	}
	state.active++
	state.seenAt = now
	return attempt, admissionBlock{}
}

func (r *healthRegistry) egressBlockLocked(key string, purpose Purpose, now time.Time) admissionBlock {
	egress := r.egress[key]
	if egress == nil {
		return admissionBlock{}
	}
	due := egress.due(purpose)
	if due.After(now) {
		return admissionBlock{action: ActionCooldown, scope: scopeEgress, kind: egress.hard.kind, until: due}
	}
	if egress.probe != nil {
		return admissionBlock{action: ActionProbeBusy, scope: scopeEgress, kind: egress.hard.kind, until: due}
	}
	if egress.active >= maxEndpointRequests || purpose == PurposeBackground && egress.background >= maxBackgroundRequests {
		if egress.slotChange == nil {
			egress.slotChange = make(chan struct{})
		}
		return admissionBlock{action: ActionQuota, slotChange: egress.slotChange}
	}
	return admissionBlock{}
}

func (r *healthRegistry) takeEgressLocked(key string, purpose Purpose) *egressAttempt {
	state := r.egress[key]
	if state == nil {
		state = &egressState{}
		r.egress[key] = state
	}
	a := &egressAttempt{key: key, state: state, epoch: state.hard.epoch}
	if !state.hard.until.IsZero() {
		state.probe = a
	}
	state.active++
	if purpose == PurposeBackground {
		state.background++
	}
	return a
}

// redirect releases the completed physical hop before checking the next.
// Holding the old slot while waiting on the new one can deadlock two aliases.
func (r *healthRegistry) redirect(a *apiAttempt, key string) admissionBlock {
	r.mu.Lock()
	var obs EndpointObservation
	defer func() {
		r.mu.Unlock()
		if obs.ObservationOrder != 0 {
			notifyEndpointObservation(obs)
		}
	}()
	now := r.now()
	if prev := a.egress; prev != nil {
		// A same-address redirect can keep its slot while the admission is
		// current. A concurrent denial invalidates it before the next hop.
		if prev.key == key && prev.epoch == prev.state.hard.epoch {
			return admissionBlock{}
		}
		if r.finishEgressLocked(a.call, prev, now, true, "") {
			obs = observationFor(a.call, a.endpoint, prev.key)
			obs.Action, obs.ObservedAt, obs.OK = ActionRequest, now, true
			obs.CooldownScope = string(scopeEgress)
			r.addGateStates(&obs, a.state, prev.state, r.egress[physicalEndpointKey(a.endpoint.API)])
			addQueryState(&obs, a.health.queries[a.call.query])
			r.orderLocked(&obs)
		}
		a.egress = nil
	}
	block := r.egressBlockLocked(key, a.call.purpose, now)
	if block.action == "" {
		a.egress = r.takeEgressLocked(key, a.call.purpose)
	}
	return block
}

func observationFor(call apiCall, ep Endpoint, key string) EndpointObservation {
	return EndpointObservation{
		Site: call.site, API: ep.API, Referer: ep.Referer,
		Token: endpointID(ep.API), Egress: endpointID(key), EntryEgress: endpointID(physicalEndpointKey(ep.API)), SharedID: ep.SharedID,
		Purpose: call.purpose, Stage: call.query.stage,
	}
}

func (r *healthRegistry) skipped(call apiCall, ep Endpoint, key string, block admissionBlock) {
	r.mu.Lock()
	obs := observationFor(call, ep, key)
	obs.Action = block.action
	obs.Kind = block.kind
	obs.NextProbeAt = block.until
	obs.CooldownScope = string(block.scope)
	obs.ObservedAt = r.now()
	state := r.sites[call.site][ep.API]
	r.addGateState(&obs, state, key, physicalEndpointKey(ep.API))
	if state != nil && state.purposes[call.purpose] != nil {
		addQueryState(&obs, state.purposes[call.purpose].queries[call.query])
	}
	r.orderLocked(&obs)
	r.mu.Unlock()
	notifyEndpointObservation(obs)
}

func isEgressDenial(kind ErrorKind) bool {
	return kind == KindAccessDenied || kind == KindRateLimited
}

func (r *healthRegistry) finishEgressLocked(call apiCall, a *egressAttempt, now time.Time, answered bool, kind ErrorKind) bool {
	state := a.state
	changed := false
	if state.hard.epoch == a.epoch && kind != KindCanceled {
		switch {
		case isEgressDenial(kind) && call.query.stage != StageList:
			state.hard.fail(now, kind)
			if kind == KindRateLimited && a.retryAfter.After(state.hard.until) {
				state.hard.until = a.retryAfter
			}
			changed = true
		case answered && !isEgressDenial(kind) && !state.hard.until.IsZero():
			state.hard.clear()
			changed = true
		}
	}
	if state.probe == a {
		state.probe = nil
	}
	state.active--
	if call.purpose == PurposeBackground {
		state.background--
	}
	if state.slotChange != nil {
		close(state.slotChange)
		state.slotChange = nil
	}
	if state.active == 0 && state.hard.until.IsZero() {
		delete(r.egress, a.key)
	}
	return changed
}

func (r *healthRegistry) finish(a *apiAttempt, answered bool, kind ErrorKind, callErr error) bool {
	if a.siteGate != nil {
		a.siteGate.finish()
	}
	r.mu.Lock()
	var obs EndpointObservation

	now := r.now()
	health := a.health
	if health.probe == a {
		health.probe = nil
	}
	a.state.active--
	defer func() {
		r.mu.Unlock()
		if obs.CooldownScope != "" {
			notifyEndpointObservation(obs)
		}
	}()

	var egressChanged bool
	key := physicalEndpointKey(a.endpoint.API)
	if hop := a.egress; hop != nil {
		key = hop.key
		egressChanged = r.finishEgressLocked(a.call, hop, now, answered, kind)
	} else {
		// This endpoint never received a physical slot. Return the station
		// token without manufacturing a successful API observation.
		return r.idRevokedLocked(a.call.site, a.endpoint.API)
	}
	if kind == KindCanceled {
		return r.idRevokedLocked(a.call.site, a.endpoint.API)
	}

	obs = observationFor(a.call, a.endpoint, key)
	obs.Action, obs.ObservedAt = ActionRequest, now
	obs.OK, obs.Kind = kind == "", kind
	obs.LastFailureAt, obs.LastSuccessAt = health.observation.LastFailureAt, health.observation.LastSuccessAt
	if obs.OK {
		obs.LastSuccessAt = now
	} else {
		obs.LastFailureAt = now
		obs.Error = strings.TrimSpace(callErr.Error())
	}

	if kind == KindIDMismatch {
		r.revokedIDs[idSpaceKey{a.call.site, a.endpoint.API}] = struct{}{}
		obs.CooldownScope = string(scopeEndpoint)
	}
	if egressChanged {
		obs.CooldownScope = string(scopeEgress)
	}
	if a.call.query.stage != StageList {
		if updateQuery(health, a, now, kind) && obs.CooldownScope == "" {
			obs.CooldownScope = string(scopeQuery)
		}
		if health.soft.epoch == a.softEpoch {
			switch kind {
			case KindNetwork, KindTimeout, KindProtocol, KindIDMismatch:
				health.soft.fail(now, kind)
				obs.CooldownScope = string(scopeEndpoint)
			case "":
				if !health.soft.until.IsZero() {
					health.soft.clear()
					obs.CooldownScope = string(scopeEndpoint)
				}
			}
		}
	}

	a.state.seenAt = now
	r.addGateState(&obs, a.state, key, physicalEndpointKey(a.endpoint.API))
	addQueryState(&obs, health.queries[a.call.query])
	r.orderLocked(&obs)
	health.observation = obs
	health.lastQuery = a.call.query
	health.lastEgress = key
	return r.idRevokedLocked(a.call.site, a.endpoint.API)
}

func updateQuery(health *purposeHealth, a *apiAttempt, now time.Time, kind ErrorKind) bool {
	key := a.call.query
	entry := health.queries[key]
	if entry != a.query || entry != nil && entry.epoch != a.queryEpoch {
		return false
	}
	if kind == "" && entry != nil {
		delete(health.queries, key)
		return true
	}
	if kind != KindUpstreamFailed {
		return false
	}
	if entry == nil {
		if health.queries == nil {
			health.queries = make(map[queryKey]*circuit)
		}
		if len(health.queries) >= maxQueryCooldownEntries {
			evictQuery(health)
		}
		entry = &circuit{}
		health.queries[key] = entry
	}
	entry.fail(now, kind)
	return true
}

func evictQuery(health *purposeHealth) {
	var oldestKey queryKey
	var oldest time.Time
	for key, entry := range health.queries {
		if health.probe != nil && health.probe.query == entry {
			continue
		}
		if oldest.IsZero() || entry.until.Before(oldest) {
			oldestKey, oldest = key, entry.until
		}
	}
	delete(health.queries, oldestKey)
}

// addGateState adds the shared and purpose-wide deadlines to an observation.
// A query cooldown is exposed through NextProbeAt for that exact query only.
func (r *healthRegistry) addGateState(obs *EndpointObservation, state *endpointState, actualKey, entryKey string) {
	r.addGateStates(obs, state, r.egress[actualKey], r.egress[entryKey])
}

func (r *healthRegistry) addGateStates(obs *EndpointObservation, state *endpointState, actual, entry *egressState) {
	obs.EgressProbeAt = time.Time{}
	obs.BackgroundEgressProbeAt = time.Time{}
	obs.EntryEgressProbeAt = time.Time{}
	obs.EntryBackgroundEgressProbeAt = time.Time{}
	obs.Failures = 0
	if actual != nil {
		obs.EgressProbeAt = actual.due(PurposePlayback)
		obs.BackgroundEgressProbeAt = actual.due(PurposeBackground)
		obs.Failures = actual.hard.failures
	}
	if entry != nil {
		obs.EntryEgressProbeAt = entry.due(PurposePlayback)
		obs.EntryBackgroundEgressProbeAt = entry.due(PurposeBackground)
	}
	actualDue, entryDue := actual.due(obs.Purpose), entry.due(obs.Purpose)
	until := maxTime(actualDue, entryDue)
	if entryDue.After(actualDue) && entry != nil {
		obs.Failures = entry.hard.failures
	}
	obs.IDSpaceRevoked = r.idRevokedLocked(obs.Site, obs.API)
	if state != nil {
		if health := state.purposes[obs.Purpose]; health != nil {
			obs.SoftProbeAt = health.soft.until
			if health.soft.until.After(until) {
				until = health.soft.until
				obs.Failures = health.soft.failures
			}
		}
	}
	obs.Cooling = until.After(r.now())
	obs.CoolingUntil = time.Time{}
	if obs.Cooling {
		obs.CoolingUntil = until
	}
	if until.After(obs.NextProbeAt) {
		obs.NextProbeAt = until
	}
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func addQueryState(obs *EndpointObservation, query *circuit) {
	if query != nil {
		obs.QueryProbeAt = query.until
		if query.until.After(obs.NextProbeAt) {
			obs.NextProbeAt = query.until
		}
	}
}

func (r *healthRegistry) stateLocked(site, api string) *endpointState {
	states := r.sites[site]
	if states == nil {
		states = make(map[string]*endpointState)
		r.sites[site] = states
	}
	if len(states) >= maxEndpointStatesPerSite {
		var oldestAPI string
		var oldest time.Time
		for key, state := range states {
			if state.active > 0 || state.pendingRecovery() {
				continue
			}
			if oldestAPI == "" || state.seenAt.Before(oldest) {
				oldestAPI, oldest = key, state.seenAt
			}
		}
		delete(states, oldestAPI)
	}
	state := &endpointState{purposes: make(map[Purpose]*purposeHealth, 2)}
	states[api] = state
	return state
}

func (r *healthRegistry) idRevokedLocked(site, api string) bool {
	_, revoked := r.revokedIDs[idSpaceKey{site, api}]
	return revoked
}

func (s *endpointState) pendingRecovery() bool {
	for _, health := range s.purposes {
		if !health.soft.until.IsZero() || len(health.queries) != 0 {
			return true
		}
	}
	return false
}

func (r *healthRegistry) observationLocked(site string, purpose Purpose, ep Endpoint) EndpointObservation {
	state := r.sites[site][ep.API]
	key := physicalEndpointKey(ep.API)
	obs := observationFor(apiCall{site: site, purpose: purpose}, ep, key)
	if state != nil {
		if health := state.purposes[purpose]; health != nil && !health.observation.ObservedAt.IsZero() {
			obs = health.observation
			key = health.lastEgress
			obs.Referer, obs.SharedID = ep.Referer, ep.SharedID
			obs.NextProbeAt = time.Time{}
			obs.SoftProbeAt = time.Time{}
			obs.QueryProbeAt = time.Time{}
			addQueryState(&obs, health.queries[health.lastQuery])
		}
	}
	r.addGateState(&obs, state, key, physicalEndpointKey(ep.API))
	return obs
}

// Health returns observations for this client's purpose and configured endpoints.
func (c *Client) Health() []EndpointObservation {
	r := endpointHealth
	r.mu.Lock()
	defer r.mu.Unlock()

	endpoints := c.endpointList()
	out := make([]EndpointObservation, 0, len(endpoints))
	for _, ep := range endpoints {
		out = append(out, r.observationLocked(c.site(), c.cfg.Purpose, ep))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].API < out[j].API })
	return out
}

// HealthSnapshot returns the process's recorded observations by site, endpoint
// and purpose. Evicted endpoints with revoked IDs retain an observation
// without a purpose. This function does not perform any network call.
func HealthSnapshot() []EndpointObservation {
	r := endpointHealth
	r.mu.Lock()
	defer r.mu.Unlock()

	var out []EndpointObservation
	observedRevocations := make(map[idSpaceKey]struct{})
	for site, states := range r.sites {
		for api, state := range states {
			for purpose, health := range state.purposes {
				obs := health.observation
				if !obs.ObservedAt.IsZero() {
					ep := Endpoint{API: api, Referer: obs.Referer, SharedID: obs.SharedID}
					current := r.observationLocked(site, purpose, ep)
					out = append(out, current)
					if current.IDSpaceRevoked {
						observedRevocations[idSpaceKey{site, api}] = struct{}{}
					}
				}
			}
		}
	}
	for key := range r.revokedIDs {
		if _, observed := observedRevocations[key]; !observed {
			out = append(out, r.observationLocked(key.site, "", Endpoint{API: key.api}))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Site != b.Site {
			return a.Site < b.Site
		}
		if a.API != b.API {
			return a.API < b.API
		}
		return a.Purpose < b.Purpose
	})
	return out
}
