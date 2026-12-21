package proxyutil

import (
	"net/http"
	"testing"
	"time"
)

func TestConfigureHTTP2LivenessSetsDefaultsAndPreservesExplicitValues(t *testing.T) {
	ConfigureHTTP2Liveness(nil)

	tr := http.DefaultTransport.(*http.Transport).Clone()
	ConfigureHTTP2Liveness(tr)
	if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout != PoolHTTP2SendPingTimeout || tr.HTTP2.PingTimeout != PoolHTTP2PingTimeout {
		t.Fatalf("unexpected HTTP2 config: %+v", tr.HTTP2)
	}

	custom := &http.Transport{HTTP2: &http.HTTP2Config{SendPingTimeout: 30 * time.Second}}
	ConfigureHTTP2Liveness(custom)
	if custom.HTTP2.SendPingTimeout != 30*time.Second || custom.HTTP2.PingTimeout != PoolHTTP2PingTimeout {
		t.Fatalf("unexpected preserved HTTP2 config: %+v", custom.HTTP2)
	}
}
