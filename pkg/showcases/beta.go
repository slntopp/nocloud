package showcases

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/slntopp/nocloud-proto/access"
	sppb "github.com/slntopp/nocloud-proto/services_providers"
	"github.com/slntopp/nocloud/pkg/nocloud"
	"github.com/slntopp/nocloud/pkg/nocloud/schema"
	sc "github.com/slntopp/nocloud/pkg/settings/client"
	"go.uber.org/zap"
)

// A beta showcase (meta.beta) is one being tested before its release: besides root, it is shown to
// the beta testers only, listed in the beta-testers setting by email or account uuid. A sub-account
// is a tester when it or its owner is one. It only hides the showcase: its plans stay public.
const betaTestersKey = "beta-testers"

// How long the testers list is kept before the setting is read again.
const betaTestersTTL = time.Minute

type BetaTesters struct {
	Emails   []string `json:"emails"`
	Accounts []string `json:"accounts"`
}

var betaTestersSetting = &sc.Setting[BetaTesters]{
	Value:       BetaTesters{Emails: []string{}, Accounts: []string{}},
	Description: "Beta testers: the accounts (by email or uuid) that see beta showcases (meta.beta). A sub-account is a tester when it or its owner is one",
	Level:       access.Level_ADMIN,
}

// betaTesters is the testers list ready to look up: emails lowercased.
type betaTesters struct {
	emails   map[string]struct{}
	accounts map[string]struct{}
}

func newBetaTesters(conf BetaTesters) betaTesters {
	t := betaTesters{emails: map[string]struct{}{}, accounts: map[string]struct{}{}}
	for _, e := range conf.Emails {
		if e = normalizeEmail(e); e != "" {
			t.emails[e] = struct{}{}
		}
	}
	for _, a := range conf.Accounts {
		if a = strings.TrimSpace(a); a != "" {
			t.accounts[a] = struct{}{}
		}
	}
	return t
}

func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func (t betaTesters) empty() bool {
	return len(t.emails) == 0 && len(t.accounts) == 0
}

// has tells whether any of the accounts, or any of their emails, is a tester.
func (t betaTesters) has(accounts []string, emails []string) bool {
	for _, a := range accounts {
		if _, ok := t.accounts[a]; ok {
			return true
		}
	}
	for _, e := range emails {
		if _, ok := t.emails[normalizeEmail(e)]; ok {
			return true
		}
	}
	return false
}

type betaTestersCache struct {
	mu      sync.Mutex
	testers betaTesters
	at      time.Time
}

// get reads the setting at most once per betaTestersTTL. Without the settings service there are no
// testers: beta showcases stay hidden, as before beta existed.
func (c *betaTestersCache) get(log *zap.Logger) betaTesters {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.at.IsZero() && time.Since(c.at) < betaTestersTTL {
		return c.testers
	}
	var conf BetaTesters
	if err := sc.Fetch(betaTestersKey, &conf, betaTestersSetting); err != nil {
		log.Warn("Failed to fetch beta testers, nobody sees beta showcases", zap.Error(err))
		conf = BetaTesters{}
	}
	c.testers = newBetaTesters(conf)
	c.at = time.Now()
	return c.testers
}

func isBeta(showcase *sppb.Showcase) bool {
	return showcase.GetMeta()["beta"].GetBoolValue()
}

const accountsEmailsQuery = `
FOR a IN @@accounts
	FILTER a._key IN @keys
	FILTER IS_STRING(a.data.email)
	RETURN a.data.email
`

// isBetaTester tells whether the requester, or the owner it is a sub-account of, is a beta tester.
func (s *ShowcasesServer) isBetaTester(ctx context.Context, requester string) bool {
	if requester == "" {
		return false
	}
	testers := s.beta.get(s.log)
	if testers.empty() {
		return false
	}

	accounts := []string{requester}
	if owner := nocloud.MemberOwner(ctx); owner != "" && owner != requester {
		accounts = append(accounts, owner)
	}
	if testers.has(accounts, nil) {
		return true
	}
	if len(testers.emails) == 0 {
		return false
	}

	c, err := s.db.Query(ctx, accountsEmailsQuery, map[string]interface{}{
		"@accounts": schema.ACCOUNTS_COL,
		"keys":      accounts,
	})
	if err != nil {
		s.log.Error("Failed to get accounts emails", zap.Strings("accounts", accounts), zap.Error(err))
		return false
	}
	defer c.Close()
	var emails []string
	for c.HasMore() {
		var email string
		if _, err := c.ReadDocument(ctx, &email); err != nil {
			s.log.Error("Failed to read account email", zap.Error(err))
			return false
		}
		emails = append(emails, email)
	}
	return testers.has(nil, emails)
}
