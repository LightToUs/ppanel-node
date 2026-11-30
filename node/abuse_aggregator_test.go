package node

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lighttous/ppanel-node/api/panel"
	"github.com/lighttous/ppanel-node/core/app/dispatcher"
)

func TestAbuseAggregatorAggregatesByHour(t *testing.T) {
	aggregator := newAbuseAggregator("node-tag", "Trojan", []panel.UserInfo{{
		Id: 42, Uuid: "user-uuid",
	}})
	defer aggregator.Close()

	first := time.Date(2026, 11, 24, 10, 5, 0, 0, time.UTC)
	second := first.Add(10 * time.Minute)
	for _, occurredAt := range []time.Time{first, second} {
		aggregator.Observe(dispatcher.AbuseEvent{
			Category:   "smtp",
			InboundTag: "node-tag",
			UserTag:    "node-tag|user-uuid",
			Target:     "tcp:mail.example.com:25",
			OccurredAt: occurredAt,
		})
	}

	aggregates := takeAbuseCountEventually(t, aggregator, 2)
	var total uint64
	firstSeenAt := second.UnixMilli()
	var lastSeenAt int64
	for _, got := range aggregates {
		if got.UID != 42 || got.Category != "smtp" || got.Protocol != "trojan" {
			t.Fatalf("unexpected aggregate: %+v", got)
		}
		if got.BucketStart != first.Truncate(time.Hour).UnixMilli() {
			t.Fatalf("unexpected bucket start: %+v", got)
		}
		total += got.Count
		firstSeenAt = min(firstSeenAt, got.FirstSeenAt)
		lastSeenAt = max(lastSeenAt, got.LastSeenAt)
	}
	if total != 2 || firstSeenAt != first.UnixMilli() || lastSeenAt != second.UnixMilli() {
		t.Fatalf(
			"aggregate total/times = %d/%d/%d, want 2/%d/%d",
			total,
			firstSeenAt,
			lastSeenAt,
			first.UnixMilli(),
			second.UnixMilli(),
		)
	}
}

func TestAbuseAggregatorRejectsUnknownIdentityAndCategory(t *testing.T) {
	aggregator := newAbuseAggregator("node-tag", "vless", []panel.UserInfo{{
		Id: 1, Uuid: "known",
	}})
	defer aggregator.Close()

	for _, event := range []dispatcher.AbuseEvent{
		{Category: "dns_failure", InboundTag: "node-tag", UserTag: "node-tag|known"},
		{Category: "smtp", InboundTag: "other-tag", UserTag: "node-tag|known"},
		{Category: "smtp", InboundTag: "node-tag", UserTag: "node-tag|unknown"},
	} {
		aggregator.Observe(event)
	}
	if got := aggregator.Take(10); len(got) != 0 {
		t.Fatalf("unexpected aggregates: %+v", got)
	}
}

func TestAbuseAggregatorQueueFullDropsWithoutBlocking(t *testing.T) {
	aggregator := &abuseAggregator{
		inboundTag: "node-tag",
		events:     make(chan normalizedAbuseEvent, 1),
		users:      map[string]int{"known": 1},
	}
	event := dispatcher.AbuseEvent{
		Category:   "smtp",
		InboundTag: "node-tag",
		UserTag:    "node-tag|known",
		OccurredAt: time.Now(),
	}
	aggregator.Observe(event)
	aggregator.Observe(event)
	if got := aggregator.Dropped(); got != 1 {
		t.Fatalf("dropped = %d, want 1", got)
	}
}

func TestAbuseAggregatorLimitsBatchAndTarget(t *testing.T) {
	users := make([]panel.UserInfo, abuseReportBatchLimit+10)
	aggregator := newAbuseAggregator("node-tag", "vless", users)
	defer aggregator.Close()
	for index := range users {
		users[index] = panel.UserInfo{Id: index + 1, Uuid: strings.Repeat("u", index%5+1) + "-" + string(rune(index+1000))}
	}
	aggregator.UpdateUsers(users)
	target := strings.Repeat("界", 200)
	for _, user := range users {
		aggregator.Observe(dispatcher.AbuseEvent{
			Category:   "private-network",
			InboundTag: "node-tag",
			UserTag:    "node-tag|" + user.Uuid,
			Target:     target,
			OccurredAt: time.Now(),
		})
	}
	aggregates := takeAbuseAggregatesEventually(t, aggregator, abuseReportBatchLimit)
	if len(aggregates) != abuseReportBatchLimit {
		t.Fatalf("batch count = %d, want %d", len(aggregates), abuseReportBatchLimit)
	}
	for _, aggregate := range aggregates {
		if len(aggregate.SampleTarget) > abuseTargetLengthLimit {
			t.Fatalf("sample target length = %d, want <= %d", len(aggregate.SampleTarget), abuseTargetLengthLimit)
		}
	}
}

func TestAbuseAggregatorTracksBoundedTargetDimensions(t *testing.T) {
	aggregator := newAbuseAggregator("node-tag", "vless", []panel.UserInfo{{
		Id: 1, Uuid: "known",
	}})
	defer aggregator.Close()

	now := time.Now().UTC()
	for _, target := range []string{
		"tcp:10.0.0.1:22",
		"tcp:10.0.0.2:80",
		"tcp:10.0.1.1:443",
		"tcp:10.0.1.1:443",
	} {
		aggregator.Observe(dispatcher.AbuseEvent{
			Category:   "private-network",
			InboundTag: "node-tag",
			UserTag:    "node-tag|known",
			Target:     target,
			OccurredAt: now,
		})
	}
	aggregates := takeAbuseCountEventually(t, aggregator, 4)
	if len(aggregates) != 1 {
		t.Fatalf("aggregate count = %d, want 1", len(aggregates))
	}
	got := aggregates[0]
	if got.UniqueTargetCount != 3 ||
		got.UniqueTargetPrefixCount != 2 ||
		got.UniqueTargetPortCount != 3 ||
		got.ActiveWindowCount != 1 {
		t.Fatalf("unexpected dimensions: %+v", got)
	}
}

func TestAbuseAggregatorTracksConsecutiveWindowsAcrossReports(t *testing.T) {
	aggregator := newAbuseAggregator("node-tag", "vless", []panel.UserInfo{{
		Id: 1, Uuid: "known",
	}})
	defer aggregator.Close()

	first := time.Date(2026, 11, 30, 12, 59, 0, 0, time.UTC)
	observe := func(at time.Time, target string) {
		aggregator.Observe(dispatcher.AbuseEvent{
			Category:   "smtp",
			InboundTag: "node-tag",
			UserTag:    "node-tag|known",
			Target:     target,
			OccurredAt: at,
		})
	}
	observe(first, "tcp:mail-a.example.com:25")
	firstBatch := takeAbuseCountEventually(t, aggregator, 1)
	if len(firstBatch) != 1 || firstBatch[0].ActiveWindowCount != 1 {
		t.Fatalf("unexpected first window: %+v", firstBatch)
	}
	observe(first.Add(time.Minute), "tcp:mail-b.example.com:25")
	secondBatch := takeAbuseCountEventually(t, aggregator, 1)
	if len(secondBatch) != 1 ||
		secondBatch[0].ActiveWindowCount != 2 ||
		secondBatch[0].WindowEventCount != 2 ||
		secondBatch[0].UniqueTargetCount != 2 {
		t.Fatalf("unexpected second window: %+v", secondBatch)
	}
}

func TestAbuseAggregatorCapsConsecutiveWindows(t *testing.T) {
	key := abuseAggregateKey{uid: 1, category: "smtp", bucketUnix: 1}
	aggregates := make(map[abuseAggregateKey]abuseAggregateValue)
	history := make(map[abuseHistoryKey]abuseWindowHistory)
	for index := 0; index < abuseActiveWindowLimit+10; index++ {
		event := normalizedAbuseEvent{
			key:        key,
			occurredAt: int64(index+1) * int64(time.Minute/time.Millisecond),
			windowUnix: int64(index+1) * 60,
		}
		if !applyAbuseEvent(aggregates, history, event) {
			t.Fatal("continuous event was unexpectedly dropped")
		}
	}
	if got := aggregates[key].activeWindowCount; got != abuseActiveWindowLimit {
		t.Fatalf(
			"active window count = %d, want capped at %d",
			got,
			abuseActiveWindowLimit,
		)
	}
}

func TestAbuseAggregatorDoesNotRewindOnOutOfOrderWindow(t *testing.T) {
	key := abuseAggregateKey{uid: 1, category: "smtp", bucketUnix: 1}
	aggregates := make(map[abuseAggregateKey]abuseAggregateValue)
	history := make(map[abuseHistoryKey]abuseWindowHistory)
	apply := func(minute int64, target uint64) {
		if !applyAbuseEvent(aggregates, history, normalizedAbuseEvent{
			key:        key,
			occurredAt: minute * int64(time.Minute/time.Millisecond),
			windowUnix: minute * 60,
			targetHash: target,
			hasTarget:  true,
		}) {
			t.Fatal("event was unexpectedly dropped")
		}
	}

	apply(101, 1)
	apply(100, 2)
	apply(98, 3)

	window := history[abuseHistoryKey{uid: 1, category: "smtp"}]
	if window.lastWindowUnix != 101*60 || window.consecutive != 2 {
		t.Fatalf("out-of-order event rewound window: %+v", window)
	}
	if window.eventCount != 2 || len(window.targets) != 2 {
		t.Fatalf("event outside current streak polluted dimensions: %+v", window)
	}
}

func TestAbuseAggregatorTakeReturnsUnderContinuousLoad(t *testing.T) {
	aggregator := newAbuseAggregator("node-tag", "vless", []panel.UserInfo{{
		Id: 1, Uuid: "known",
	}})
	defer aggregator.Close()

	stop := make(chan struct{})
	done := make(chan struct{})
	for worker := 0; worker < 16; worker++ {
		go func(worker int) {
			defer func() { done <- struct{}{} }()
			for index := 0; ; index++ {
				select {
				case <-stop:
					return
				default:
					aggregator.Observe(dispatcher.AbuseEvent{
						Category:   "smtp",
						InboundTag: "node-tag",
						UserTag:    "node-tag|known",
						Target:     fmt.Sprintf("tcp:mail-%d.example.com:25", worker),
						OccurredAt: time.Now(),
					})
				}
			}
		}(worker)
	}

	result := make(chan []panel.AbuseAggregate, 1)
	go func() {
		result <- aggregator.Take(abuseReportBatchLimit)
	}()
	select {
	case <-result:
	case <-time.After(2 * time.Second):
		close(stop)
		for range 16 {
			<-done
		}
		t.Fatal("Take blocked while events were continuously produced")
	}
	close(stop)
	for range 16 {
		<-done
	}
}

func TestNormalizeAbuseTargetIPv6(t *testing.T) {
	_, _, port, targetOK, prefixOK, portOK := normalizeAbuseTarget("tcp:[fd00::1]:443")
	if !targetOK || !prefixOK || !portOK || port != 443 {
		t.Fatalf(
			"normalize target = target:%v prefix:%v port:%v/%d",
			targetOK,
			prefixOK,
			portOK,
			port,
		)
	}
}

func takeAbuseAggregatesEventually(
	t *testing.T,
	aggregator *abuseAggregator,
	want int,
) []panel.AbuseAggregate {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	var result []panel.AbuseAggregate
	for len(result) < want && time.Now().Before(deadline) {
		result = append(result, aggregator.Take(want-len(result))...)
		if len(result) < want {
			time.Sleep(time.Millisecond)
		}
	}
	return result
}

func takeAbuseCountEventually(
	t *testing.T,
	aggregator *abuseAggregator,
	want uint64,
) []panel.AbuseAggregate {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	var result []panel.AbuseAggregate
	var total uint64
	for total < want && time.Now().Before(deadline) {
		batch := aggregator.Take(abuseReportBatchLimit)
		result = append(result, batch...)
		for _, aggregate := range batch {
			total += aggregate.Count
		}
		if total < want {
			time.Sleep(time.Millisecond)
		}
	}
	return result
}
