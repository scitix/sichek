/*
Copyright 2024 The Scitix Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package collector

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func rdmaQoSSample(bf bool) string {
	var s strings.Builder
	s.WriteString("DCBX mode: OS controlled\nPriority trust state: dscp\ndscp2prio mapping:\n")
	for prio := 0; prio <= 7; prio++ {
		fmt.Fprintf(&s, "\tprio:%d dscp:", prio)
		for i := prio * 8; i < prio*8+8; i++ {
			n := i
			if bf && i == 40 {
				n = 59
			}
			if bf && i == 59 {
				n = 40
			}
			fmt.Fprintf(&s, "%02d,", n)
		}
		s.WriteByte('\n')
	}
	s.WriteString("default priority: 0\nPFC configuration:\n\tpriority 7 6 5 4 3 2 1 0\n\tenabled  0 0 1 0 0 0 0 0\n\tbuffer   0 0 1 0 0 0 0 0\n")
	for i := 0; i < 8; i++ {
		fmt.Fprintf(&s, " tc: %d ratelimit: unlimited, ", i)
		if bf {
			pct := 0
			if i == 0 || i == 5 {
				pct = 50
			}
			fmt.Fprintf(&s, "tsa: ets, bw: %d%%\n", pct)
		} else {
			s.WriteString("tsa: vendor\n")
		}
		fmt.Fprintf(&s, "        priority: %d\n", i)
	}
	return s.String()
}

func TestEndpointQoS(t *testing.T) {
	for _, bf := range []bool{true, false} {
		t.Run(fmt.Sprintf("ets=%v", bf), func(t *testing.T) {
			q := parseQoS(rdmaQoSSample(bf))
			require.Equal(t, "ok", q.Status, "%v", q.Issues)
			require.Equal(t, "OS controlled", q.DCBXMode)
			require.Equal(t, "dscp", q.Trust)
			require.Len(t, q.DSCPToPriority, 64)
			require.Len(t, q.TrafficClasses, 8)
			for i := 0; i < 8; i++ {
				v := 0
				if i == 5 {
					v = 1
				}
				require.Equal(t, v, *q.PFC[i].Enabled)
				require.Equal(t, v, *q.PFC[i].Buffer)
				tc := q.TrafficClasses[i]
				require.Equal(t, i, tc.TC)
				require.Equal(t, []int{i}, tc.Priorities)
				require.Equal(t, "unlimited", tc.RateLimit)
				if bf {
					expected := 0
					if i == 0 || i == 5 {
						expected = 50
					}
					require.Equal(t, "ets", tc.TSA)
					require.Equal(t, expected, *tc.BandwidthPercent)
				} else {
					require.Equal(t, "vendor", tc.TSA)
					require.Nil(t, tc.BandwidthPercent)
				}
			}
			if bf {
				require.Equal(t, 5, q.DSCPToPriority[59])
			} else {
				for i := 40; i <= 47; i++ {
					require.Equal(t, 5, q.DSCPToPriority[i])
				}
			}
		})
	}
	t.Run("retains multiple priorities per TC", func(t *testing.T) {
		// A TC may have no assigned priority. Other TCs may list two.
		raw := strings.Replace(rdmaQoSSample(false), "priority: 6\n", "", 1)
		raw = strings.Replace(raw, "priority: 7\n", "priority: 6\n    priority: 7\n", 1)
		q := parseQoS(raw)
		require.Equal(t, "ok", q.Status, "%v", q.Issues)
		require.Equal(t, []int{6, 7}, q.TrafficClasses[7].Priorities)
		require.Equal(t, []int{}, q.TrafficClasses[6].Priorities)
	})
	t.Run("conflicting DSCP and truncated PFC", func(t *testing.T) {
		raw := strings.Replace(rdmaQoSSample(false), "prio:0 dscp:00", "prio:0 dscp:08", 1)
		raw = strings.Replace(raw, "buffer   0 0 1 0 0 0 0 0", "buffer   0 0 1", 1)
		q := parseQoS(raw)
		require.Equal(t, "partial", q.Status)
		require.NotContains(t, q.DSCPToPriority, 8)
		require.Contains(t, fmt.Sprint(q.Issues), "dscp_to_priority")
		require.Nil(t, q.PFC[0].Buffer)
		require.Equal(t, 1, *q.PFC[5].Buffer)
		require.Equal(t, "vendor", q.TrafficClasses[0].TSA)
	})
	t.Run("ETS without reported bandwidth", func(t *testing.T) {
		q := parseQoS(strings.Replace(rdmaQoSSample(true), ", bw: 50%", "", 1))
		require.Equal(t, "partial", q.Status)
		require.Nil(t, q.TrafficClasses[0].BandwidthPercent)
		require.Equal(t, 50, *q.TrafficClasses[5].BandwidthPercent)
	})
	t.Run("unsupported by device", func(t *testing.T) {
		src := sources{run: func(context.Context, string, ...string) ([]byte, error) {
			return []byte("Operation not supported by the device"), errors.New("exit status 1")
		}}
		q := readQoS(context.Background(), src, "net0")
		require.Equal(t, "unsupported", q.Status)
		require.NotEmpty(t, q.Reason)
		require.Nil(t, q.PFC)
	})
	t.Run("missing tool", func(t *testing.T) {
		calls := 0
		src := sources{run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			calls++
			require.Equal(t, "mlnx_qos", name)
			require.Equal(t, []string{"-i", "net0"}, args)
			return nil, errors.New("executable not found")
		}}
		q := readQoS(context.Background(), src, "net0")
		require.Equal(t, 1, calls)
		require.Equal(t, "unavailable", q.Status)
		require.Contains(t, q.Reason, "executable not found")
		require.Nil(t, q.TrafficClasses)
	})
}
