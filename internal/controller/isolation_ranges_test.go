package controller

import (
	"slices"
	"testing"
)

// A project's pods open no connection to the ranges the operator names, nor
// to the metadata service and the pods of others (shpyrd-spec-014).
func TestTheRangesAProjectDoesNotReach(t *testing.T) {
	for _, tc := range []struct {
		pods    string
		blocked []string
		want    []string
	}{
		{"", nil, []string{linkLocalCIDR}},
		{"10.0.4.0/22", nil, []string{linkLocalCIDR, "10.0.4.0/22"}},
		{"10.0.4.0/22", []string{"10.0.1.0/24", "10.0.2.0/24"}, []string{linkLocalCIDR, "10.0.4.0/22", "10.0.1.0/24", "10.0.2.0/24"}},
	} {
		var got []string
		for _, rule := range (Config{PodCIDR: tc.pods, BlockedCIDRs: tc.blocked}).isolationPolicy().Egress {
			for _, to := range rule.To {
				if to.IPBlock != nil {
					got = append(got, to.IPBlock.Except...)
				}
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("pods %q, blocked %v: %v", tc.pods, tc.blocked, got)
		}
	}
}
