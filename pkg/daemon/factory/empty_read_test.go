// Copyright 2026 The Zenlayer Authors
// SPDX-License-Identifier: Apache-2.0

package factory

import (
	"errors"
	"testing"

	zecCom "github.com/zenlayer/zenlayercloud-sdk-go/zenlayercloud/common"
	zecApi "github.com/zenlayer/zenlayercloud-sdk-go/zenlayercloud/zec20250901"

	"github.com/zenlayer/zenlayer-vpc-cni-k8s/pkg/daemon/utils"
)

// noNICInstanceEC2 describes the instance with no interface at all.
type noNICInstanceEC2 struct{ countingEC2 }

func (*noNICInstanceEC2) DescribeInstances([]string) (*zecApi.DescribeInstancesResponse, error) {
	return &zecApi.DescribeInstancesResponse{Response: &zecApi.DescribeInstancesResponseParams{
		TotalCount: new(1),
		DataSet:    []*zecApi.InstanceInfo{{InstanceId: new("i-test")}},
	}}, nil
}

// An instance read with no interface is a failed read here too: counted as
// zero, every interface would look unmanaged-free and the limits move.
func TestTotalAttachedEniCntRejectsZero(t *testing.T) {
	api := &ZecAPIImpl{
		ec2Client:              &noNICInstanceEC2{},
		InstanceMetadataGetter: &InstanceMetadata{InstanceId: "i-test", RegionId: "reg-test"},
	}
	if n, err := api.GetTotalAttachedEniCnt(); !errors.Is(err, ErrNoAttachedNIC) {
		t.Fatalf("GetTotalAttachedEniCnt() = %d, %v; want ErrNoAttachedNIC", n, err)
	}
}

// lostPageEC2 lists the first page of a multi-page answer; every later page
// comes back empty.
type lostPageEC2 struct {
	countingEC2
	first []*zecApi.NicInfo
	total int
}

func (c *lostPageEC2) DescribeNetworkInterfaceAttributes(req *zecApi.DescribeNetworkInterfacesRequest,
) (*zecApi.DescribeNetworkInterfacesResponse, error) {
	p := &zecApi.DescribeNetworkInterfacesResponseParams{TotalCount: new(0)}
	if zecCom.ToInteger(req.PageNum) == 1 {
		p.TotalCount, p.DataSet = new(c.total), c.first
	}
	return &zecApi.DescribeNetworkInterfacesResponse{Response: p}, nil
}

// A page that comes back empty ends the listing with the filters applied: the
// leak sweep deletes what this returns, and an unfiltered page would hand it
// detached interfaces this plugin never created.
func TestLostPageStillFilteredToOwnInterfaces(t *testing.T) {
	own := nicWith("own", map[string]string{utils.TagKeyCreatedBy: utils.TagValueCreatedBy, utils.TagKeyInstanceID: "i-test"})
	own.NicId, own.NicType = new("eni-own"), new(ENITypeSecondary)
	foreign := nicWith("foreign", nil)
	foreign.NicId, foreign.NicType = new("eni-foreign"), new(ENITypeSecondary)
	api := &ZecAPIImpl{
		ec2Client:              &lostPageEC2{first: []*zecApi.NicInfo{own, foreign}, total: 2 * maxPageSize},
		InstanceMetadataGetter: &InstanceMetadata{InstanceId: "i-test", RegionId: "reg-test"},
	}
	nics, err := api.getUnAttachedENIs()
	if err != nil {
		t.Fatal(err)
	}
	if len(nics) != 1 || zecCom.ToString(nics[0].NicId) != "eni-own" {
		var got []string
		for _, n := range nics {
			got = append(got, zecCom.ToString(n.NicId))
		}
		t.Fatalf("got %v; want only eni-own", got)
	}
}
