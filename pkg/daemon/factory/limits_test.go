// Copyright 2026 The Zenlayer Authors
// SPDX-License-Identifier: Apache-2.0

package factory

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	zecApi "github.com/zenlayer/zenlayercloud-sdk-go/zenlayercloud/zec20250901"
)

func TestDefaultLimit(t *testing.T) {
	tests := []struct {
		vcpu      int
		wantVNICs int
		wantIPs   int
	}{
		{1, 2, 6},
		{2, 2, 10},
		{3, 2, 10},
		{4, 2, 15},
		{8, 2, 15},
		{12, 3, 15},
		{15, 3, 15},
		{16, 4, 30},
		{20, 5, 30},
		{24, 6, 30},
		{48, 12, 30},
		{128, 32, 30},
		{129, 32, 30},
	}
	for _, tt := range tests {
		got, err := defaultLimit("z2a.cpu.x", tt.vcpu)
		if err != nil {
			t.Fatalf("%d vCPU: %v", tt.vcpu, err)
		}
		want := InstanceLimitsAttr{ENIQuota: tt.wantVNICs, IPv4MaxPerENI: tt.wantIPs, IPv6CidrMaxPerENI: 1}
		if got != want {
			t.Errorf("%d vCPU: got %s, want %s", tt.vcpu, got, want)
		}
	}
	for _, vcpu := range []int{0, -1} {
		if _, err := defaultLimit("z2a.cpu.x", vcpu); err == nil {
			t.Errorf("vcpu=%d: want an error, got nil", vcpu)
		}
	}
}

// fakeClock is a settable clock for limitCache.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// scripted answers each fetch with the next result; the last one repeats.
type scripted struct {
	mu      sync.Mutex
	calls   int
	results []fetchResult
}

type fetchResult struct {
	attr InstanceLimitsAttr
	err  error
}

func (s *scripted) fetch(context.Context, string) (InstanceLimitsAttr, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.results[min(s.calls, len(s.results)-1)]
	s.calls++
	return r.attr, r.err
}

func (s *scripted) count() int { s.mu.Lock(); defer s.mu.Unlock(); return s.calls }

func newTestProvider(s *scripted) (*limitProvider, *fakeClock) {
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	cache := newLimitCache()
	cache.now = clock.now
	return &limitProvider{cache: cache, fetch: s.fetch}, clock
}

var (
	platformAttr = InstanceLimitsAttr{ENIQuota: 5, IPv4MaxPerENI: 30, IPv6CidrMaxPerENI: 1}
	errAPI       = errors.New("api unavailable")
)

func TestGetLimitPlatformAnswerReusedForInterval(t *testing.T) {
	s := &scripted{results: []fetchResult{{attr: platformAttr}}}
	p, clock := newTestProvider(s)

	for range 3 {
		got, err := p.GetLimit(context.Background(), "z2a.std.9", 9)
		if err != nil || got.Source != LimitFromPlatform || got.InstanceLimitsAttr != platformAttr {
			t.Fatalf("got %+v, %v", got, err)
		}
		clock.add(limitQueryInterval / 4)
	}
	if n := s.count(); n != 1 {
		t.Fatalf("fetched %d times within the interval, want 1", n)
	}

	clock.add(limitQueryInterval)
	if _, err := p.GetLimit(context.Background(), "z2a.std.9", 9); err != nil {
		t.Fatal(err)
	}
	if n := s.count(); n != 2 {
		t.Errorf("fetched %d times after the interval, want 2", n)
	}
}

// Never answered: the vCPU default, and a failure starts no wait -- the next
// call asks again.
func TestGetLimitDefaultThenRecovers(t *testing.T) {
	s := &scripted{results: []fetchResult{{err: errAPI}, {attr: platformAttr}}}
	p, _ := newTestProvider(s)

	got, err := p.GetLimit(context.Background(), "z2a.std.9", 2)
	if err != nil {
		t.Fatal(err)
	}
	want := InstanceLimitsAttr{ENIQuota: 2, IPv4MaxPerENI: 10, IPv6CidrMaxPerENI: 1}
	if got.Source != LimitFromDefault || got.InstanceLimitsAttr != want || !errors.Is(got.Cause, errAPI) {
		t.Fatalf("got %+v, want the 2 vCPU default with the cause", got)
	}

	got, err = p.GetLimit(context.Background(), "z2a.std.9", 2)
	if err != nil || got.Source != LimitFromPlatform || got.InstanceLimitsAttr != platformAttr {
		t.Fatalf("second call: got %+v, %v; want the platform answer", got, err)
	}
	if n := s.count(); n != 2 {
		t.Errorf("fetched %d times, want 2", n)
	}
}

// Answered once, then failing: the last answer, not the default.
func TestGetLimitKeepsLastKnown(t *testing.T) {
	s := &scripted{results: []fetchResult{{attr: platformAttr}, {err: errAPI}}}
	p, clock := newTestProvider(s)

	if _, err := p.GetLimit(context.Background(), "z2a.std.9", 2); err != nil {
		t.Fatal(err)
	}
	clock.add(limitQueryInterval)
	for range 2 {
		got, err := p.GetLimit(context.Background(), "z2a.std.9", 2)
		if err != nil || got.Source != LimitFromLastKnown || got.InstanceLimitsAttr != platformAttr {
			t.Fatalf("got %+v, %v; want the last known answer", got, err)
		}
	}
	// Each failed call asked again.
	if n := s.count(); n != 3 {
		t.Errorf("fetched %d times, want 3", n)
	}
}

func TestGetLimitNoAnswerNoVCPU(t *testing.T) {
	p, _ := newTestProvider(&scripted{results: []fetchResult{{err: errAPI}}})
	if _, err := p.GetLimit(context.Background(), "z2a.std.9", 0); !errors.Is(err, errAPI) {
		t.Errorf("err = %v, want one wrapping %v", err, errAPI)
	}
}

// Types are cached apart.
func TestGetLimitPerType(t *testing.T) {
	s := &scripted{results: []fetchResult{{attr: platformAttr}}}
	p, _ := newTestProvider(s)
	for _, typ := range []string{"z2a.cpu.4", "z2a.cpu.8", "z2a.cpu.4"} {
		if _, err := p.GetLimit(context.Background(), typ, 4); err != nil {
			t.Fatal(err)
		}
	}
	if n := s.count(); n != 2 {
		t.Errorf("fetched %d times for two types, want 2", n)
	}
}

// Concurrent callers for one type collapse into one query.
func TestGetLimitSingleflight(t *testing.T) {
	var calls int32
	release := make(chan struct{})
	p, _ := newTestProvider(nil)
	p.fetch = func(context.Context, string) (InstanceLimitsAttr, error) {
		atomic.AddInt32(&calls, 1)
		<-release
		return platformAttr, nil
	}

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if _, err := p.GetLimit(context.Background(), "z2a.cpu.32", 32); err != nil {
				t.Error(err)
			}
		})
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Errorf("fetched %d times for 10 concurrent callers, want 1", n)
	}
}

type networkLimitsEC2 struct {
	*countingEC2
	resp *zecApi.DescribeInstanceTypeNetworkLimitsResponse
	err  error
	got  []string
}

func (n *networkLimitsEC2) DescribeInstanceTypeNetworkLimits(types []string) (*zecApi.DescribeInstanceTypeNetworkLimitsResponse, error) {
	n.got = types
	return n.resp, n.err
}

func limitsResp(items ...*zecApi.InstanceTypeNetworkLimit) *zecApi.DescribeInstanceTypeNetworkLimitsResponse {
	return &zecApi.DescribeInstanceTypeNetworkLimitsResponse{
		Response: &zecApi.DescribeInstanceTypeNetworkLimitsResponseParams{NetworkLimitSet: items},
	}
}

func limitItem(typ string, nics, ips *int) *zecApi.InstanceTypeNetworkLimit {
	return &zecApi.InstanceTypeNetworkLimit{InstanceType: &typ, MaxNicCount: nics, MaxIpv4PerNic: ips}
}

func TestFetchNetworkLimits(t *testing.T) {
	ok := &networkLimitsEC2{resp: limitsResp(limitItem("z2a.std.9", new(5), new(30)))}
	got, err := fetchNetworkLimits(ok, "z2a.std.9")
	if err != nil {
		t.Fatal(err)
	}
	if got != platformAttr {
		t.Errorf("got %s, want %s", got, platformAttr)
	}
	if len(ok.got) != 1 || ok.got[0] != "z2a.std.9" {
		t.Errorf("queried %v, want only the instance's own type", ok.got)
	}

	bad := map[string]*networkLimitsEC2{
		"api error":     {err: errors.New("INVALID_INSTANCE_TYPE_NOT_FOUND")},
		"nil response":  {},
		"type missing":  {resp: limitsResp(limitItem("z2a.cpu.8", new(2), new(15)))},
		"nil nic count": {resp: limitsResp(limitItem("z2a.std.9", nil, new(15)))},
		"zero ip count": {resp: limitsResp(limitItem("z2a.std.9", new(2), new(0)))},
	}
	for name, c := range bad {
		if _, err := fetchNetworkLimits(c, "z2a.std.9"); err == nil {
			t.Errorf("%s: want an error, got nil", name)
		}
	}
	if _, err := fetchNetworkLimits(ok, ""); err == nil {
		t.Error("empty instance type: want an error, got nil")
	}
}

// instanceEC2 describes one instance and answers the limits query from n.
type instanceEC2 struct {
	*networkLimitsEC2
	instanceType string
	vcpu         int
}

func (e *instanceEC2) DescribeInstances([]string) (*zecApi.DescribeInstancesResponse, error) {
	return &zecApi.DescribeInstancesResponse{Response: &zecApi.DescribeInstancesResponseParams{
		DataSet: []*zecApi.InstanceInfo{{InstanceType: &e.instanceType, Cpu: &e.vcpu}},
	}}, nil
}

// GetInstanceLimit carries the source through, so callers can tell a fallback
// from a platform answer.
func TestGetInstanceLimitReportsSource(t *testing.T) {
	fake := &instanceEC2{networkLimitsEC2: &networkLimitsEC2{err: errAPI}, instanceType: "z2a.cpu.16", vcpu: 16}
	api := &ZecAPIImpl{
		ec2Client:              fake,
		InstanceMetadataGetter: &InstanceMetadata{InstanceId: "i-test"},
		limits:                 &limitProvider{cache: newLimitCache(), fetch: func(_ context.Context, typ string) (InstanceLimitsAttr, error) { return fetchNetworkLimits(fake, typ) }},
	}

	l, err := api.GetInstanceLimit()
	if err != nil {
		t.Fatal(err)
	}
	if l.Source != LimitFromDefault || l.ENIQuota != 4 || l.IPv4MaxPerENI != 30 || l.SourceCause == nil {
		t.Fatalf("got %s source %s cause %v; want the 16 vCPU default", l, l.Source, l.SourceCause)
	}

	fake.err, fake.resp = nil, limitsResp(limitItem("z2a.cpu.16", new(6), new(30)))
	l, err = api.GetInstanceLimit()
	if err != nil {
		t.Fatal(err)
	}
	if l.Source != LimitFromPlatform || l.ENIQuota != 6 {
		t.Fatalf("got %s source %s; want the platform answer", l, l.Source)
	}
}
