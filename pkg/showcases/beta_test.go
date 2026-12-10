package showcases

import (
	"testing"

	sppb "github.com/slntopp/nocloud-proto/services_providers"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestBetaTestersHas(t *testing.T) {
	testers := newBetaTesters(BetaTesters{
		Emails:   []string{" Tester@Example.com ", ""},
		Accounts: []string{"acc-1", " "},
	})

	if testers.empty() {
		t.Fatal("testers must not be empty")
	}
	if len(testers.emails) != 1 || len(testers.accounts) != 1 {
		t.Fatalf("blank entries must be dropped, got %v %v", testers.emails, testers.accounts)
	}

	cases := []struct {
		name     string
		accounts []string
		emails   []string
		want     bool
	}{
		{"account uuid", []string{"acc-1"}, nil, true},
		{"owner uuid after the member", []string{"member", "acc-1"}, nil, true},
		{"email in another case", nil, []string{"tester@EXAMPLE.com"}, true},
		{"someone else", []string{"acc-2"}, []string{"other@example.com"}, false},
		{"nothing", nil, nil, false},
	}
	for _, c := range cases {
		if got := testers.has(c.accounts, c.emails); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestBetaTestersEmpty(t *testing.T) {
	if !newBetaTesters(BetaTesters{}).empty() {
		t.Fatal("no testers must be empty")
	}
}

func TestIsBeta(t *testing.T) {
	beta := &sppb.Showcase{Meta: map[string]*structpb.Value{"beta": structpb.NewBoolValue(true)}}
	off := &sppb.Showcase{Meta: map[string]*structpb.Value{"beta": structpb.NewBoolValue(false)}}
	if !isBeta(beta) || isBeta(off) || isBeta(&sppb.Showcase{}) || isBeta(nil) {
		t.Fatal("isBeta must read meta.beta")
	}
}
