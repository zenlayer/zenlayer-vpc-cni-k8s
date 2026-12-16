// Copyright 2026 The Zenlayer Authors
// SPDX-License-Identifier: Apache-2.0

package factory

import (
	"context"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	zecCom "github.com/zenlayer/zenlayercloud-sdk-go/zenlayercloud/common"

	"github.com/zenlayer/zenlayer-vpc-cni-k8s/pkg/zapi/ec2"
)

// limitQueryInterval is how long a successful answer from the platform is
// reused. A failed query starts no wait: the next refresh asks again.
const limitQueryInterval = 10 * time.Minute

// LimitSource says where a resolved limit came from.
type LimitSource int

const (
	// LimitFromPlatform is an answer the platform gave within
	// limitQueryInterval. The zero value, so a limit built elsewhere reads as
	// authoritative.
	LimitFromPlatform LimitSource = iota
	// LimitFromLastKnown is an older platform answer, kept because the latest
	// query failed.
	LimitFromLastKnown
	// LimitFromDefault is computed from the vCPU count, because the platform
	// has never answered for this instance type.
	LimitFromDefault
)

func (s LimitSource) String() string {
	switch s {
	case LimitFromPlatform:
		return "platform"
	case LimitFromLastKnown:
		return "last known"
	case LimitFromDefault:
		return "default"
	}
	return fmt.Sprintf("LimitSource(%d)", int(s))
}

// LimitResult is a resolved limit and where it came from. Cause is the failed
// query behind any source other than LimitFromPlatform.
type LimitResult struct {
	InstanceLimitsAttr
	Source LimitSource
	Cause  error
}

// LimitProvider resolves the networking limits of an instance type.
type LimitProvider interface {
	// GetLimit returns instanceType's limits. vcpu is used only when the
	// platform has never answered for instanceType. It fails only when there
	// is neither a platform answer nor a usable vcpu.
	GetLimit(ctx context.Context, instanceType string, vcpu int) (LimitResult, error)
}

// fetchFn asks the platform for one instance type's limits.
type fetchFn func(ctx context.Context, instanceType string) (InstanceLimitsAttr, error)

type limitEntry struct {
	attr      InstanceLimitsAttr
	fetchedAt time.Time
}

// limitCache holds the platform's answers by instance type. One per process:
// the controlplane serves many nodes, and nodes of one type share an answer.
type limitCache struct {
	sf  singleflight.Group
	now func() time.Time

	mu      sync.Mutex
	entries map[string]limitEntry
}

func newLimitCache() *limitCache {
	return &limitCache{now: time.Now, entries: map[string]limitEntry{}}
}

var sharedLimitCache = newLimitCache()

type limitProvider struct {
	cache *limitCache
	fetch fetchFn
}

// NewLimitProvider returns the provider backed by DescribeInstanceTypeNetworkLimits.
func NewLimitProvider(client ec2.EC2) LimitProvider {
	return &limitProvider{
		cache: sharedLimitCache,
		fetch: func(_ context.Context, instanceType string) (InstanceLimitsAttr, error) {
			return fetchNetworkLimits(client, instanceType)
		},
	}
}

func (p *limitProvider) GetLimit(ctx context.Context, instanceType string, vcpu int) (LimitResult, error) {
	c := p.cache
	c.mu.Lock()
	entry, known := c.entries[instanceType]
	c.mu.Unlock()
	if known && c.now().Sub(entry.fetchedAt) < limitQueryInterval {
		return LimitResult{InstanceLimitsAttr: entry.attr}, nil
	}

	// No retry here: the caller refreshes periodically and asks again.
	v, err, _ := c.sf.Do(instanceType, func() (any, error) {
		attr, fetchErr := p.fetch(ctx, instanceType)
		if fetchErr != nil {
			return nil, fetchErr
		}
		c.mu.Lock()
		c.entries[instanceType] = limitEntry{attr: attr, fetchedAt: c.now()}
		c.mu.Unlock()
		return attr, nil
	})
	if err == nil {
		if attr, ok := v.(InstanceLimitsAttr); ok {
			return LimitResult{InstanceLimitsAttr: attr}, nil
		}
		err = fmt.Errorf("network limits of %s came back as %T", instanceType, v)
	}

	// Read again: a concurrent flight may have stored an answer since.
	c.mu.Lock()
	entry, known = c.entries[instanceType]
	c.mu.Unlock()
	if known {
		return LimitResult{InstanceLimitsAttr: entry.attr, Source: LimitFromLastKnown, Cause: err}, nil
	}
	def, defErr := defaultLimit(instanceType, vcpu)
	if defErr != nil {
		return LimitResult{}, fmt.Errorf("query network limits of %s: %w; no default either: %v", instanceType, err, defErr)
	}
	return LimitResult{InstanceLimitsAttr: def, Source: LimitFromDefault, Cause: err}, nil
}

// fetchNetworkLimits reads one instance type from DescribeInstanceTypeNetworkLimits.
// Both platform figures include the primary -- maxNicCount the instance's own
// interface, maxIpv4PerNic the interface's own address -- as ENIQuota and
// IPv4MaxPerENI do.
func fetchNetworkLimits(client ec2.EC2, instanceType string) (InstanceLimitsAttr, error) {
	if instanceType == "" {
		return InstanceLimitsAttr{}, fmt.Errorf("instance type is empty")
	}
	resp, err := client.DescribeInstanceTypeNetworkLimits([]string{instanceType})
	if err != nil {
		return InstanceLimitsAttr{}, err
	}
	if resp == nil || resp.Response == nil {
		return InstanceLimitsAttr{}, fmt.Errorf("empty response")
	}
	for _, l := range resp.Response.NetworkLimitSet {
		if l == nil || zecCom.ToString(l.InstanceType) != instanceType {
			continue
		}
		if l.MaxNicCount == nil || l.MaxIpv4PerNic == nil || *l.MaxNicCount < 1 || *l.MaxIpv4PerNic < 1 {
			return InstanceLimitsAttr{}, fmt.Errorf("invalid limits for %s: maxNicCount=%v maxIpv4PerNic=%v",
				instanceType, intOrNil(l.MaxNicCount), intOrNil(l.MaxIpv4PerNic))
		}
		return InstanceLimitsAttr{
			ENIQuota:          *l.MaxNicCount,
			IPv4MaxPerENI:     *l.MaxIpv4PerNic,
			IPv6CidrMaxPerENI: ipv6CidrPerVNIC,
		}, nil
	}
	return InstanceLimitsAttr{}, fmt.Errorf("response does not list instance type %s", instanceType)
}

func intOrNil(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

// ipv6CidrPerVNIC is not reported by the platform; one /96 block per interface
// is what the datapath assumes.
const ipv6CidrPerVNIC = 1

// defaultLimit computes the limits from the vCPU count, for an instance type
// the platform has never answered for. Interfaces grow by one per 4 vCPU from
// a floor of 2; addresses per interface step up at 2, 4 and 16 vCPU. Both
// figures include the primary.
func defaultLimit(instanceType string, vcpu int) (InstanceLimitsAttr, error) {
	if vcpu <= 0 {
		return InstanceLimitsAttr{}, fmt.Errorf("instance type %q has %d vCPU, cannot compute default network limits",
			instanceType, vcpu)
	}
	ipv4 := 6
	switch {
	case vcpu >= 16:
		ipv4 = 30
	case vcpu >= 4:
		ipv4 = 15
	case vcpu >= 2:
		ipv4 = 10
	}
	return InstanceLimitsAttr{
		ENIQuota:          max(2, vcpu/4),
		IPv4MaxPerENI:     ipv4,
		IPv6CidrMaxPerENI: ipv6CidrPerVNIC,
	}, nil
}
