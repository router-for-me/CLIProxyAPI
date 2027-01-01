package home

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginstore"
)

func TestBootstrapConfigRecoversDuringFencing(t *testing.T) {
	var discovery, reads atomic.Int32
	client, commands := newRedisCommandTestClient(t, func(args []string) string {
		switch strings.ToUpper(args[0]) {
		case "CLUSTER":
			if discovery.Add(1) == 1 {
				return ""
			}
			return "$22\r\n{\"ok\":true,\"nodes\":[]}\r\n"
		case "GET":
			if reads.Add(1) == 1 {
				return ""
			}
			return "$2\r\n{}\r\n"
		}
		return balanceTestRedisReply(args)
	})
	client.homeCfg.DisableClusterDiscovery = false
	client.testOperationTimeout = time.Second
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	got, errGet := client.BootstrapConfig(ctx)
	if errGet != nil || string(got) != "{}" || discovery.Load() != 3 || reads.Load() != 2 {
		t.Fatalf("config=%q error=%v discovery=%d reads=%d", got, errGet, discovery.Load(), reads.Load())
	}
	for _, args := range commands.All() {
		switch strings.ToUpper(args[0]) {
		case "RPOP", "RPUSH", "SUBSCRIBE", "CERTIFICATE":
			t.Fatalf("startup issued %s", args[0])
		}
	}
}

func TestBootstrapConfigDistinguishesHomeRejections(t *testing.T) {
	for _, tc := range []struct {
		reply string
		retry bool
	}{
		{"ERR runtime not ready", true},
		{"ERR invalid credentials", false},
	} {
		t.Run(tc.reply, func(t *testing.T) {
			var reads atomic.Int32
			client, _ := newRedisCommandTestClient(t, func(args []string) string {
				if strings.EqualFold(args[0], "GET") {
					if reads.Add(1) == 1 {
						return "-" + tc.reply + "\r\n"
					}
					return "$2\r\n{}\r\n"
				}
				return balanceTestRedisReply(args)
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			raw, errGet := client.BootstrapConfig(ctx)
			if tc.retry {
				if errGet != nil || string(raw) != "{}" || reads.Load() != 2 {
					t.Fatalf("error=%v config=%q reads=%d", errGet, raw, reads.Load())
				}
			} else if errGet == nil || errGet.Error() != tc.reply || reads.Load() != 1 {
				t.Fatalf("permanent rejection: error=%v reads=%d", errGet, reads.Load())
			}
		})
	}
}

func TestBootstrapCertificateDoesNotRepeatSentRequest(t *testing.T) {
	client, commands := newRedisCommandTestClient(t, func([]string) string { return "" })
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, errRequest := requestClientCertificate(ctx, homeJWTClaims{
		IP: client.homeCfg.Host, Port: client.homeCfg.Port,
		CertificateID: "test", EnrollmentSecret: "single-use",
	}, []byte("test-csr"))
	if attempts := commands.CountCommandKey("CERTIFICATE", "REQUEST"); !errors.Is(errRequest, io.EOF) || attempts != 1 {
		t.Fatalf("lost enrollment reply: error=%v requests=%d", errRequest, attempts)
	}
}

func TestBootstrapPluginSyncRetriesOnlyPlanRead(t *testing.T) {
	plan, errMarshal := json.Marshal(pluginstore.PluginSyncResponse{
		SchemaVersion: pluginstore.PluginSyncSchemaVersion,
		ExpiresAt:     time.Now().UTC().Add(time.Minute),
		Items:         []pluginstore.PluginSyncItem{},
	})
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	var reads atomic.Int32
	client, commands := newRedisCommandTestClient(t, func(args []string) string {
		if strings.EqualFold(args[0], "GET") {
			if reads.Add(1) == 1 {
				return ""
			}
			return fmt.Sprintf("$%d\r\n%s\r\n", len(plan), plan)
		}
		return balanceTestRedisReply(args)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	response, errPlan := client.BootstrapPluginSync(ctx, pluginstore.PluginSyncRequest{
		SchemaVersion: pluginstore.PluginSyncSchemaVersion, GOOS: "linux", GOARCH: "amd64",
	})
	defer response.Clear()
	if errPlan != nil || response.SchemaVersion != pluginstore.PluginSyncSchemaVersion || commands.CountCommandKey("GET", redisKeyPluginSync) != 2 {
		t.Fatalf("plan reads=%d error=%v", reads.Load(), errPlan)
	}
}

func TestBootstrapRetryBudgetAndCancellation(t *testing.T) {
	for _, cancelEarly := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			want, elapsed := context.DeadlineExceeded, 30*time.Second
			if cancelEarly {
				want, elapsed = context.Canceled, 10*time.Millisecond
				time.AfterFunc(elapsed, cancel)
			}
			start, attempts := time.Now(), 0
			_, errRun := retryBootstrap(ctx, "test", func(ctx context.Context) (bool, error) {
				attempts++
				return false, fmt.Errorf("%w: %w", errClusterDiscoveryTransport, io.EOF)
			})
			if !errors.Is(errRun, want) || time.Since(start) != elapsed || (cancelEarly && attempts != 1) ||
				(!cancelEarly && (attempts < 10 || attempts > 35)) {
				t.Fatalf("attempts=%d elapsed=%s error=%v", attempts, time.Since(start), errRun)
			}
		})
	}
}

func TestBootstrapRetriesOnlyTransportErrors(t *testing.T) {
	for _, errRun := range []error{io.ErrUnexpectedEOF, io.ErrClosedPipe, syscall.ECONNRESET, syscall.EPIPE,
		&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, &net.DNSError{IsTemporary: true}} {
		if !transientBootstrapError(fmt.Errorf("read: %w", errRun)) {
			t.Errorf("unexpected permanent error: %v", errRun)
		}
	}
	for _, errRun := range []error{ErrConfigNotFound, ErrEmptyResponse, ErrPluginSyncUnsupported,
		errors.New("ERR invalid credentials"), &net.DNSError{IsNotFound: true},
		fmt.Errorf("%w: %w", errClusterDiscoveryTransport, &tls.CertificateVerificationError{Err: errors.New("invalid certificate")})} {
		attempts := 0
		_, errResult := retryBootstrap(t.Context(), "test", func(context.Context) (bool, error) {
			attempts++
			if attempts > 1 {
				t.Fatal("retried a permanent failure")
			}
			return false, errRun
		})
		if !errors.Is(errResult, errRun) || attempts != 1 {
			t.Fatalf("got error=%v attempts=%d, want %v once", errResult, attempts, errRun)
		}
	}
}
