package codex

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

type journalTestValue struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Expired string `json:"expired"`
}

func decodeJournalTestValue(value ojson.Result) (journalTestValue, error) {
	if !value.IsObject() || value.Get("access_token").String() == "" {
		return journalTestValue{}, fmt.Errorf("invalid test receipt")
	}
	return journalTestValue{
		Access:  value.Get("access_token").String(),
		Refresh: value.Get("refresh_token").String(),
		Expired: value.Get("expired").String(),
	}, nil
}

func TestJournalRefreshWrapperKeepsCodexKeys(t *testing.T) {
	journal := &memoryRefreshJournal{}
	ctx := context.Background()
	first, errFirst := journalRefresh(ctx, journal, ClientID, "grant-a", func() (*CodexTokenData, error) {
		return &CodexTokenData{AccessToken: "access-b", RefreshToken: "grant-b", Expire: "2999-01-01T00:00:00Z"}, nil
	}, decodeRefreshReceipt)
	if errFirst != nil || first == nil || first.AccessToken != "access-b" {
		t.Fatalf("first refresh: value=%v error=%v", first, errFirst)
	}
	if _, exists := journal.receipts[refreshGrantKey(ClientID, "grant-a")]; !exists {
		t.Fatal("wrapper did not store the receipt under the Codex grant key")
	}
	if len(journal.receipts) != 1 {
		t.Fatalf("wrapper stored %d receipts, want 1", len(journal.receipts))
	}
	// A late caller follows the chain using the Codex key of the next grant.
	if errComplete := journal.RefreshComplete(ctx, refreshGrantKey(ClientID, "grant-b"), []byte(`{"value":{"access_token":"access-c","refresh_token":"grant-c","expired":"2999-01-01T00:00:00Z"}}`)); errComplete != nil {
		t.Fatal(errComplete)
	}
	late, errLate := journalRefresh(ctx, journal, ClientID, "grant-a", func() (*CodexTokenData, error) {
		t.Fatal("late caller must not run the exchange")
		return nil, nil
	}, decodeRefreshReceipt)
	if errLate != nil || late == nil || late.AccessToken != "access-c" {
		t.Fatalf("late caller did not follow the Codex chain: value=%v error=%v", late, errLate)
	}
}

func TestJournalRefreshAcceptExpiredReturnsTailValue(t *testing.T) {
	journal := &memoryRefreshJournal{}
	ctx := context.Background()
	key := strings.Repeat("a", 64)
	nextKey := strings.Repeat("b", 64)
	if claimed, errClaim := journal.RefreshClaim(ctx, key); errClaim != nil || !claimed {
		t.Fatalf("claim: %v %v", claimed, errClaim)
	}
	if errComplete := journal.RefreshComplete(ctx, key, []byte(`{"value":{"access_token":"access-1","refresh_token":"grant-1","expired":"2000-01-01T00:00:00Z"}}`)); errComplete != nil {
		t.Fatal(errComplete)
	}
	grant := func(acceptExpired bool) RefreshGrant[journalTestValue] {
		return RefreshGrant[journalTestValue]{
			Key:     key,
			NextKey: func(ojson.Result) string { return nextKey },
			Run: func() (journalTestValue, error) {
				t.Fatal("late caller must not run the exchange")
				return journalTestValue{}, nil
			},
			Decode:        decodeJournalTestValue,
			AcceptExpired: acceptExpired,
		}
	}
	if _, errStrict := JournalRefresh(ctx, journal, grant(false)); !IsRefreshOutcomeUnknown(errStrict) {
		t.Fatalf("expired receipt without AcceptExpired: error=%v, want outcome unknown", errStrict)
	}
	value, errAccept := JournalRefresh(ctx, journal, grant(true))
	if errAccept != nil || value.Access != "access-1" || value.Expired != "2000-01-01T00:00:00Z" {
		t.Fatalf("AcceptExpired did not return the tail value: value=%+v error=%v", value, errAccept)
	}
	if receipt, errRead := journal.RefreshRead(ctx, nextKey); errRead != nil || len(receipt) != 0 {
		t.Fatalf("reading the tail must not claim the next grant: receipt=%q error=%v", receipt, errRead)
	}
}

func TestJournalRefreshCustomRejectCode(t *testing.T) {
	journal := &memoryRefreshJournal{}
	ctx := context.Background()
	key := strings.Repeat("c", 64)
	_, errRun := JournalRefresh(ctx, journal, RefreshGrant[journalTestValue]{
		Key:     key,
		NextKey: func(ojson.Result) string { return "" },
		Run: func() (journalTestValue, error) {
			return journalTestValue{}, fmt.Errorf("upstream said invalid_grant with secret body text")
		},
		Decode: decodeJournalTestValue,
		Reject: func(error) string { return "status 400 invalid_grant" },
	})
	if errRun == nil {
		t.Fatal("rejected exchange returned no error")
	}
	receipt, errRead := journal.RefreshRead(ctx, key)
	if errRead != nil {
		t.Fatal(errRead)
	}
	if got := ojson.ParseBytes(receipt).Get("rejected").String(); got != "status 400 invalid_grant" {
		t.Fatalf("rejected receipt code = %q, want custom code; receipt=%s", got, receipt)
	}
	_, errLate := JournalRefresh(ctx, journal, RefreshGrant[journalTestValue]{
		Key:     key,
		NextKey: func(ojson.Result) string { return "" },
		Run: func() (journalTestValue, error) {
			t.Fatal("late caller must not run the exchange")
			return journalTestValue{}, nil
		},
		Decode: decodeJournalTestValue,
	})
	if errLate == nil || errLate.Error() != "token refresh rejected: status 400 invalid_grant" {
		t.Fatalf("late caller error = %v", errLate)
	}
}
