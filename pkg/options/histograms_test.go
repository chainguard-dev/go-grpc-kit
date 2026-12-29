/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package options

import (
	"os"
	"strings"
	"testing"

	"github.com/kelseyhightower/envconfig"
	"github.com/prometheus/client_golang/prometheus"
)

const (
	handlingHistogram = "grpc_client_handling_seconds"
	recvHistogram     = "grpc_client_msg_recv_handling_seconds"
	sendHistogram     = "grpc_client_msg_send_handling_seconds"

	recvEnv = "ENABLE_CLIENT_STREAM_RECEIVE_TIME_HISTOGRAM"
	sendEnv = "ENABLE_CLIENT_STREAM_SEND_TIME_HISTOGRAM"
)

// describedHistograms reports which client histograms c describes. Describe
// only emits the histograms that were configured, while Collect emits
// nothing for a histogram that has not been observed, so Describe is the
// reliable signal here.
func describedHistograms(c prometheus.Collector) map[string]bool {
	ch := make(chan *prometheus.Desc)
	go func() {
		c.Describe(ch)
		close(ch)
	}()

	got := map[string]bool{}
	for d := range ch {
		for _, n := range []string{handlingHistogram, recvHistogram, sendHistogram} {
			if strings.Contains(d.String(), `fqName: "`+n+`"`) {
				got[n] = true
			}
		}
	}
	return got
}

// unsetEnv removes key for the rest of the test and restores it afterwards.
// envconfig rejects a bool set to "", so the variable must be truly unset
// for its default to apply.
func unsetEnv(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unset %s: %v", key, err)
	}
}

// processEnv parses the whole envStruct, so it unsets GRPC_CLIENT_MAX_RETRY
// first: an ambient value that is not a valid uint, "" included, would make
// envconfig fail.
func processEnv(t *testing.T) envStruct {
	t.Helper()
	unsetEnv(t, "GRPC_CLIENT_MAX_RETRY")
	var env envStruct
	if err := envconfig.Process("", &env); err != nil {
		t.Fatalf("process env: %v", err)
	}
	return env
}

func TestClientHistogramDefaults(t *testing.T) {
	unsetEnv(t, "ENABLE_CLIENT_HANDLING_TIME_HISTOGRAM")
	unsetEnv(t, recvEnv)
	unsetEnv(t, sendEnv)

	got := describedHistograms(newClientMetrics(processEnv(t)))

	if !got[handlingHistogram] {
		t.Errorf("%s should be on by default", handlingHistogram)
	}
	for _, n := range []string{recvHistogram, sendHistogram} {
		if got[n] {
			t.Errorf("%s should be off by default", n)
		}
	}
}

func TestClientHistogramOptIn(t *testing.T) {
	cases := []struct {
		name     string
		recv     bool
		send     bool
		wantRecv bool
		wantSend bool
	}{
		{name: "recv only", recv: true, wantRecv: true},
		{name: "send only", send: true, wantSend: true},
		{name: "both", recv: true, send: true, wantRecv: true, wantSend: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			unsetEnv(t, "ENABLE_CLIENT_HANDLING_TIME_HISTOGRAM")
			unsetEnv(t, recvEnv)
			unsetEnv(t, sendEnv)
			if tc.recv {
				t.Setenv(recvEnv, "true")
			}
			if tc.send {
				t.Setenv(sendEnv, "true")
			}

			got := describedHistograms(newClientMetrics(processEnv(t)))

			if !got[handlingHistogram] {
				t.Errorf("%s should stay on", handlingHistogram)
			}
			if got[recvHistogram] != tc.wantRecv {
				t.Errorf("%s described = %t, want %t",
					recvHistogram, got[recvHistogram], tc.wantRecv)
			}
			if got[sendHistogram] != tc.wantSend {
				t.Errorf("%s described = %t, want %t",
					sendHistogram, got[sendHistogram], tc.wantSend)
			}
		})
	}
}
