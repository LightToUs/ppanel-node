package node

import (
	"hash/fnv"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/lighttous/ppanel-node/api/panel"
	"github.com/lighttous/ppanel-node/core/app/dispatcher"
)

const (
	abuseEventQueueCapacity = 1024
	abuseAggregateKeyLimit  = 2048
	abuseReportBatchLimit   = 200
	abuseTargetLengthLimit  = 255
	abuseAggregateCountMax  = 1_000_000_000
	abuseUniqueTargetLimit  = 64
	abuseUniquePrefixLimit  = 32
	abuseUniquePortLimit    = 64
	abuseActiveWindowLimit  = 360
	abuseWindowHistoryLimit = abuseAggregateKeyLimit * 2
)

type abuseAggregateKey struct {
	uid        int
	category   string
	bucketUnix int64
}

type abuseHistoryKey struct {
	uid      int
	category string
}

type abuseAggregateValue struct {
	count             uint64
	firstSeenAt       int64
	lastSeenAt        int64
	sampleTarget      string
	targets           map[uint64]struct{}
	prefixes          map[uint64]struct{}
	ports             map[uint16]struct{}
	activeWindowCount uint64
	windowEventCount  uint64
}

type normalizedAbuseEvent struct {
	key          abuseAggregateKey
	occurredAt   int64
	sampleTarget string
	targetHash   uint64
	prefixHash   uint64
	targetPort   uint16
	hasTarget    bool
	hasPrefix    bool
	hasPort      bool
	windowUnix   int64
}

type abuseWindowHistory struct {
	lastWindowUnix int64
	consecutive    uint64
	lastSeenAt     int64
	targets        map[uint64]struct{}
	prefixes       map[uint64]struct{}
	ports          map[uint16]struct{}
	eventCount     uint64
}

type abuseTakeRequest struct {
	limit    int
	response chan []panel.AbuseAggregate
}

type abuseAggregator struct {
	inboundTag string
	protocol   string

	events chan normalizedAbuseEvent
	take   chan abuseTakeRequest
	stop   chan struct{}
	done   chan struct{}

	usersMu sync.RWMutex
	users   map[string]int
	dropped atomic.Uint64
}

func newAbuseAggregator(inboundTag, protocol string, users []panel.UserInfo) *abuseAggregator {
	aggregator := &abuseAggregator{
		inboundTag: inboundTag,
		protocol:   strings.ToLower(strings.TrimSpace(protocol)),
		events:     make(chan normalizedAbuseEvent, abuseEventQueueCapacity),
		take:       make(chan abuseTakeRequest),
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
	}
	aggregator.UpdateUsers(users)
	go aggregator.run()
	return aggregator
}

func (a *abuseAggregator) UpdateUsers(users []panel.UserInfo) {
	if a == nil {
		return
	}
	next := make(map[string]int, len(users))
	for _, user := range users {
		if user.Id > 0 && user.Uuid != "" {
			next[user.Uuid] = user.Id
		}
	}
	a.usersMu.Lock()
	a.users = next
	a.usersMu.Unlock()
}

func (a *abuseAggregator) Observe(event dispatcher.AbuseEvent) {
	if a == nil || event.InboundTag != a.inboundTag || !validAbuseCategory(event.Category) {
		return
	}
	prefix := a.inboundTag + "|"
	if !strings.HasPrefix(event.UserTag, prefix) {
		return
	}
	userUUID := strings.TrimPrefix(event.UserTag, prefix)
	a.usersMu.RLock()
	uid, exists := a.users[userUUID]
	a.usersMu.RUnlock()
	if !exists {
		return
	}
	occurredAt := event.OccurredAt
	if occurredAt.IsZero() {
		occurredAt = time.Now()
	}
	bucketUnix := occurredAt.UTC().Truncate(time.Hour).Unix()
	normalized := normalizedAbuseEvent{
		key: abuseAggregateKey{
			uid:        uid,
			category:   event.Category,
			bucketUnix: bucketUnix,
		},
		occurredAt:   occurredAt.UnixMilli(),
		sampleTarget: truncateUTF8(strings.TrimSpace(event.Target), abuseTargetLengthLimit),
		windowUnix:   occurredAt.UTC().Truncate(time.Minute).Unix(),
	}
	normalized.targetHash, normalized.prefixHash, normalized.targetPort,
		normalized.hasTarget, normalized.hasPrefix, normalized.hasPort =
		normalizeAbuseTarget(event.Target)
	select {
	case a.events <- normalized:
	default:
		a.dropped.Add(1)
	}
}

func (a *abuseAggregator) Take(limit int) []panel.AbuseAggregate {
	if a == nil || limit <= 0 {
		return nil
	}
	response := make(chan []panel.AbuseAggregate, 1)
	request := abuseTakeRequest{limit: min(limit, abuseReportBatchLimit), response: response}
	select {
	case a.take <- request:
	case <-a.done:
		return nil
	}
	select {
	case aggregates := <-response:
		return aggregates
	case <-a.done:
		return nil
	}
}

func (a *abuseAggregator) Dropped() uint64 {
	if a == nil {
		return 0
	}
	return a.dropped.Swap(0)
}

func (a *abuseAggregator) Close() {
	if a == nil {
		return
	}
	select {
	case <-a.done:
		return
	default:
		close(a.stop)
		<-a.done
	}
}

func (a *abuseAggregator) run() {
	defer close(a.done)
	aggregates := make(map[abuseAggregateKey]abuseAggregateValue)
	history := make(map[abuseHistoryKey]abuseWindowHistory)
	for {
		select {
		case event := <-a.events:
			if !applyAbuseEvent(aggregates, history, event) {
				a.dropped.Add(1)
			}
		case request := <-a.take:
			queued := len(a.events)
			for index := 0; index < queued; index++ {
				select {
				case event := <-a.events:
					if !applyAbuseEvent(aggregates, history, event) {
						a.dropped.Add(1)
					}
				case <-a.stop:
					return
				default:
					goto drained
				}
			}
		drained:
			result := make([]panel.AbuseAggregate, 0, min(request.limit, len(aggregates)))
			for key, value := range aggregates {
				result = append(result, panel.AbuseAggregate{
					EventID:                 uuid.NewString(),
					UID:                     key.uid,
					Category:                key.category,
					Protocol:                a.protocol,
					Count:                   value.count,
					WindowEventCount:        value.windowEventCount,
					UniqueTargetCount:       uint64(len(value.targets)),
					UniqueTargetPrefixCount: uint64(len(value.prefixes)),
					UniqueTargetPortCount:   uint64(len(value.ports)),
					ActiveWindowCount:       value.activeWindowCount,
					BucketStart:             key.bucketUnix * 1000,
					FirstSeenAt:             value.firstSeenAt,
					LastSeenAt:              value.lastSeenAt,
					SampleTarget:            value.sampleTarget,
				})
				delete(aggregates, key)
				if len(result) >= request.limit {
					break
				}
			}
			if len(history) > abuseWindowHistoryLimit {
				cutoff := time.Now().Add(-2 * time.Hour).UnixMilli()
				for key, value := range history {
					if value.lastSeenAt < cutoff {
						delete(history, key)
					}
				}
			}
			request.response <- result
		case <-a.stop:
			return
		}
	}
}

func applyAbuseEvent(
	aggregates map[abuseAggregateKey]abuseAggregateValue,
	history map[abuseHistoryKey]abuseWindowHistory,
	event normalizedAbuseEvent,
) bool {
	value, exists := aggregates[event.key]
	if !exists && len(aggregates) >= abuseAggregateKeyLimit {
		return false
	}
	if value.count < abuseAggregateCountMax {
		value.count++
	}
	if value.firstSeenAt == 0 || event.occurredAt < value.firstSeenAt {
		value.firstSeenAt = event.occurredAt
	}
	if event.occurredAt > value.lastSeenAt {
		value.lastSeenAt = event.occurredAt
	}
	if value.sampleTarget == "" {
		value.sampleTarget = event.sampleTarget
	}
	historyKey := abuseHistoryKey{
		uid:      event.key.uid,
		category: event.key.category,
	}
	window, historyExists := history[historyKey]
	if !historyExists && len(history) >= abuseWindowHistoryLimit {
		pruneOldestAbuseWindow(history)
	}
	includeInWindow := true
	switch {
	case window.lastWindowUnix == 0:
		window.consecutive = 1
		window.lastWindowUnix = event.windowUnix
	case event.windowUnix > window.lastWindowUnix:
		if window.lastWindowUnix+60 == event.windowUnix {
			if window.consecutive < abuseActiveWindowLimit {
				window.consecutive++
			}
		} else {
			window.consecutive = 1
			window.targets = nil
			window.prefixes = nil
			window.ports = nil
			window.eventCount = 0
		}
		window.lastWindowUnix = event.windowUnix
	case event.windowUnix < window.lastWindowUnix:
		consecutive := max(window.consecutive, 1)
		earliestWindow := window.lastWindowUnix - int64(consecutive-1)*60
		switch {
		case event.windowUnix == earliestWindow-60:
			if window.consecutive < abuseActiveWindowLimit {
				window.consecutive++
			}
		case event.windowUnix < earliestWindow:
			includeInWindow = false
		}
	}
	if includeInWindow && event.hasTarget {
		if window.targets == nil {
			window.targets = make(map[uint64]struct{})
		}
		addBoundedHash(window.targets, event.targetHash, abuseUniqueTargetLimit)
	}
	if includeInWindow && event.hasPrefix {
		if window.prefixes == nil {
			window.prefixes = make(map[uint64]struct{})
		}
		addBoundedHash(window.prefixes, event.prefixHash, abuseUniquePrefixLimit)
	}
	if includeInWindow && event.hasPort {
		if window.ports == nil {
			window.ports = make(map[uint16]struct{})
		}
		if len(window.ports) < abuseUniquePortLimit {
			window.ports[event.targetPort] = struct{}{}
		}
	}
	if event.occurredAt > window.lastSeenAt {
		window.lastSeenAt = event.occurredAt
	}
	if includeInWindow && window.eventCount < abuseAggregateCountMax {
		window.eventCount++
	}
	history[historyKey] = window
	value.targets = window.targets
	value.prefixes = window.prefixes
	value.ports = window.ports
	value.activeWindowCount = window.consecutive
	value.windowEventCount = window.eventCount
	aggregates[event.key] = value
	return true
}

func pruneOldestAbuseWindow(history map[abuseHistoryKey]abuseWindowHistory) {
	var (
		oldestKey abuseHistoryKey
		oldestAt  int64
		found     bool
	)
	for key, value := range history {
		if !found || value.lastSeenAt < oldestAt {
			oldestKey = key
			oldestAt = value.lastSeenAt
			found = true
		}
	}
	if found {
		delete(history, oldestKey)
	}
}

func addBoundedHash(values map[uint64]struct{}, value uint64, limit int) {
	if len(values) >= limit {
		return
	}
	values[value] = struct{}{}
}

func normalizeAbuseTarget(target string) (
	targetHash uint64,
	prefixHash uint64,
	port uint16,
	hasTarget bool,
	hasPrefix bool,
	hasPort bool,
) {
	target = strings.TrimSpace(strings.ToLower(target))
	if target == "" {
		return
	}
	if index := strings.IndexByte(target, ':'); index >= 0 {
		network := target[:index]
		if network == "tcp" || network == "udp" {
			target = target[index+1:]
		}
	}
	host, portValue, err := net.SplitHostPort(target)
	if err != nil {
		lastColon := strings.LastIndexByte(target, ':')
		if lastColon > 0 {
			host = strings.Trim(target[:lastColon], "[]")
			portValue = target[lastColon+1:]
		} else {
			host = strings.Trim(target, "[]")
		}
	}
	host = strings.TrimSpace(strings.ToLower(host))
	if host == "" {
		return
	}
	targetHash = hashAbuseDimension("target:" + host)
	hasTarget = true
	if ip := net.ParseIP(host); ip != nil {
		if ipv4 := ip.To4(); ipv4 != nil {
			prefixHash = hashAbuseDimension(
				"prefix:" + net.IPv4(ipv4[0], ipv4[1], ipv4[2], 0).String() + "/24",
			)
		} else {
			masked := ip.Mask(net.CIDRMask(64, 128))
			prefixHash = hashAbuseDimension("prefix:" + masked.String() + "/64")
		}
	} else {
		prefixHash = hashAbuseDimension("domain:" + host)
	}
	hasPrefix = true
	parsedPort, err := strconv.ParseUint(portValue, 10, 16)
	if err == nil && parsedPort > 0 {
		port = uint16(parsedPort)
		hasPort = true
	}
	return
}

func hashAbuseDimension(value string) uint64 {
	hasher := fnv.New64a()
	_, _ = hasher.Write([]byte(value))
	return hasher.Sum64()
}

func validAbuseCategory(category string) bool {
	switch category {
	case "private-network", "smtp", "bittorrent":
		return true
	default:
		return false
	}
}

func truncateUTF8(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	value = value[:limit]
	for !utf8.ValidString(value) {
		value = value[:len(value)-1]
	}
	return value
}
