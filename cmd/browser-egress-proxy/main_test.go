package main

import (
	"flag"
	"testing"
)

func TestProxyOptionsTimeout(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want int
	}{
		{name: "default", want: 120},
		{name: "override", args: []string{"-max-timeout-sec=55"}, want: 55},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options, err := proxyOptions(
				flag.NewFlagSet(tc.name, flag.ContinueOnError),
				tc.args,
				"user",
				"secret",
			)
			if err != nil || options.Policy.MaxTimeoutSec != tc.want {
				t.Fatalf(
					"proxy max timeout = %ds, want %ds (%v)",
					options.Policy.MaxTimeoutSec,
					tc.want,
					err,
				)
			}
		})
	}
}
