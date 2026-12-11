package main

import "testing"

func TestShouldKickSSHAllOnGuardEnable(t *testing.T) {
	tr := true
	fa := false
	cases := []struct {
		name        string
		prevEnabled bool
		enabled     bool
		req         *bool
		want        bool
	}{
		{"默认开启会清空会话", false, true, nil, true},
		{"显式要求清空", false, true, &tr, true},
		{"显式要求不清空", false, true, &fa, false},
		{"关闭拦截从不清会话", true, false, nil, false},
		{"关闭拦截即使显式要求也不清", true, false, &tr, false},
		{"重复开启不重复清空", true, true, nil, false},
		{"重复开启且显式要求也不清", true, true, &tr, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldKickSSHAllOnGuardEnable(tc.prevEnabled, tc.enabled, tc.req); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
