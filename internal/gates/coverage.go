package gates

import (
	"fmt"
	"strings"
)

// This file is the credential coverage matrix: one matrix for the redactor,
// `secret-scan`, `content-scan` and the fixture projector. It exists once, here,
// as data; each consumer's own test iterates it.
//
// A row id has the form C-n. Rows C-1 to C-11 are the credential shapes the
// gateway must never leak or commit; C-12 (the seal) and C-13
// (`encrypted_content`) are values the gateway itself handles. Columns are the
// consumers. Every (row, column) pair carries a disposition: covered, with the
// patterns and the planted forms, or n/a with a reason. CoverageCompleteness
// fails on any pair without one.
//
// Planted forms are assembled at run time (see Join and Bracket): this file is
// production source that `make secret-scan` reads, so no secret-shaped literal
// appears in it whole. The values are synthetic and carry no credential.

// Column is one consumer of the matrix.
type Column string

const (
	ColRedactorValue Column = "redactor-value"
	ColRedactorKey   Column = "redactor-key"
	ColSecretScan    Column = "secret-scan"
	ColContentScan   Column = "content-scan"
	ColFP            Column = "fixture-projector"
)

// Columns lists the consumers in table order.
var Columns = []Column{ColRedactorValue, ColRedactorKey, ColSecretScan, ColContentScan, ColFP}

// FPReplace names the fixture projector's rule in a covered FP cell: the value
// is replaced. The projector's own test proves it.
const FPReplace = "FP-REPLACE"

// Form is one planted form of a row. Each is one test case per covered cell.
type Form struct {
	Name string
	// Key is the key name the secret sits under, for the key layers ("" for a
	// bare value).
	Key string
	// Value is the secret-shaped string whose absence a redactor test asserts.
	Value func() string
	// Text is the whole planted text (the form as it would appear in a log
	// line, a file or a header dump).
	Text func() string
}

// Cell is the disposition of one (row, column) pair.
type Cell struct {
	// Covered is true when the consumer covers the row. A cell that is not
	// covered is n/a and must carry a Reason.
	Covered bool
	// Patterns names the patterns (or, for a key layer, the key fragments)
	// that cover the row in this column.
	Patterns []string
	// Forms names the row's planted forms this cell is judged on.
	Forms []string
	// Reason is the stated reason for an n/a cell, or a note on a covered one.
	Reason string
	// Proof names the test that proves a cell this package does not execute
	// (the FP column).
	Proof string
}

// Negative is a form that a consumer must leave alone.
type Negative struct {
	Form    Form
	Columns []Column
}

// Row is one row of the matrix.
type Row struct {
	ID        string
	Title     string
	Forms     []Form
	Negatives []Negative
	Cells     map[Column]Cell
}

// Form returns the row's form called name.
func (r Row) Form(name string) (Form, bool) {
	for _, f := range r.Forms {
		if f.Name == name {
			return f, true
		}
	}
	return Form{}, false
}

// CoverageRowIDs is the pinned row set, in table order.
var CoverageRowIDs = []string{"C-1", "C-2", "C-3", "C-4", "C-5", "C-6", "C-7", "C-8", "C-9", "C-10", "C-11", "C-12", "C-13"}

// CitedPatterns returns the distinct pattern names the matrix cites in column
// col, in first-seen order. A consumer's test checks each against the
// patterns it really has.
func CitedPatterns(rows []Row, col Column) []string {
	var out []string
	seen := map[string]bool{}
	for _, r := range rows {
		c := r.Cells[col]
		if !c.Covered {
			continue
		}
		for _, p := range c.Patterns {
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	return out
}

// CoverageCompleteness returns one problem per defect in rows: a missing row or
// column, a pair with no disposition, a covered cell with no pattern or form
// (or a form the row does not have), an n/a cell with no reason, a scanning
// cell that names a pattern its consumer does not have, or a key cell whose
// fragments and forms do not line up. An empty result means the matrix is
// complete. Mechanical.
func CoverageCompleteness(rows []Row) []string {
	var bad []string
	have := map[string]bool{}
	for _, r := range rows {
		have[r.ID] = true
	}
	for _, id := range CoverageRowIDs {
		if !have[id] {
			bad = append(bad, "missing row "+id)
		}
	}
	if len(rows) != len(CoverageRowIDs) {
		bad = append(bad, fmt.Sprintf("matrix has %d rows, pinned set has %d", len(rows), len(CoverageRowIDs)))
	}
	secret, content := names(SecretScanPatterns()), names(ContentScanPatterns())
	content[KeyLayerName] = true
	for _, r := range rows {
		for _, col := range Columns {
			c, ok := r.Cells[col]
			where := r.ID + " / " + string(col)
			if !ok {
				bad = append(bad, where+": no disposition")
				continue
			}
			if !c.Covered {
				if strings.TrimSpace(c.Reason) == "" {
					bad = append(bad, where+": n/a cell has no reason")
				}
				continue
			}
			if len(c.Patterns) == 0 {
				bad = append(bad, where+": covered cell names no pattern")
			}
			if len(c.Forms) == 0 {
				bad = append(bad, where+": covered cell names no planted form")
			}
			for _, fn := range c.Forms {
				if _, ok := r.Form(fn); !ok {
					bad = append(bad, where+": unknown form "+fn)
				}
			}
			switch col {
			case ColSecretScan:
				bad = append(bad, unknownNames(where, c.Patterns, secret)...)
			case ColContentScan:
				bad = append(bad, unknownNames(where, c.Patterns, content)...)
			case ColRedactorKey:
				bad = append(bad, keyCellProblems(where, r, c)...)
			case ColFP:
				if c.Proof == "" {
					bad = append(bad, where+": covered FP cell names no proof")
				}
			}
		}
		for _, n := range r.Negatives {
			if len(n.Columns) == 0 {
				bad = append(bad, r.ID+": negative form "+n.Form.Name+" names no column")
			}
		}
	}
	return bad
}

func names(ps []*Pattern) map[string]bool {
	m := map[string]bool{}
	for _, p := range ps {
		m[p.Name] = true
	}
	return m
}

func unknownNames(where string, cited []string, known map[string]bool) []string {
	var bad []string
	for _, n := range cited {
		if !known[n] {
			bad = append(bad, where+": cites a pattern the consumer does not have: "+n)
		}
	}
	return bad
}

// keyCellProblems checks that a redactor key cell's forms all carry a key, that
// each form's normalized key contains one of the cell's fragments, and that
// each fragment is exercised by at least one form.
func keyCellProblems(where string, r Row, c Cell) []string {
	var bad []string
	used := map[string]bool{}
	for _, fn := range c.Forms {
		f, ok := r.Form(fn)
		if !ok {
			continue
		}
		if f.Key == "" {
			bad = append(bad, where+": form "+fn+" has no key for a key-layer cell")
			continue
		}
		hit := false
		nk := NormalizeKey(f.Key)
		for _, frag := range c.Patterns {
			if strings.Contains(nk, frag) {
				used[frag] = true
				hit = true
			}
		}
		if !hit {
			bad = append(bad, where+": form "+fn+" has key "+f.Key+", which none of the cell's fragments matches")
		}
	}
	for _, frag := range c.Patterns {
		if !used[frag] {
			bad = append(bad, where+": fragment "+frag+" is exercised by no form")
		}
	}
	return bad
}

// ---- synthetic values, assembled at run time (see Join) ------------------------

// opaque returns a deterministic n-character string over [a-z0-9] that starts
// with tag (so every planted value is distinct and findable).
func opaque(tag string, n int) string {
	const filler = "q7k2m9x4w1z8c5v3b6n0"
	s := tag
	for i := 0; len(s) < n; i++ {
		s += string(filler[i%len(filler)])
	}
	return s[:n]
}

// jwt returns a three-segment JWT-shaped string: a header, a payload and a
// signature segment. tag makes each one distinct; the signature segment is the
// part an incomplete redactor would leave behind.
func jwt(tag string) string {
	return Join("ey", "Jh", "bGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9") + "." +
		Join("ey", "Jz", "dWIiOiJzeW50aGV0aWMt") + opaque(tag, 10) + "." +
		"sig" + opaque(tag, 24)
}

// JWTSignature returns the signature segment of a planted JWT, so a test can
// assert it is gone from the output on its own.
func JWTSignature(v string) string {
	i := strings.LastIndex(v, ".")
	return v[i+1:]
}

// uuid returns a UUID-shaped string (8-4-4-4-12 hex digits) derived from tag.
func uuid(tag string) string {
	src := opaque(tag, 32)
	hex := make([]byte, len(src))
	for i := 0; i < len(src); i++ {
		hex[i] = "0123456789abcdef"[int(src[i])%16]
	}
	h := string(hex)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func skKey(tag string) string   { return Join("s", "k-", "proj-") + opaque(tag, 28) }
func oatKey(tag string) string  { return Join("s", "k-ant-oa", "t01-") + opaque(tag, 28) }
func akiaKey(tag string) string { return Join("AKI", "A") + strings.ToUpper(opaque(tag, 16)) }
func sealVal(tag string) string { return Join("pgw1.chat", "gpt.") + opaque(tag, 28) }
func pemHead() string           { return Join("-----", "BEGIN PRIVATE KEY-----") }

// oatShort is the retained client-token prefix with a body below PAT-SK's
// 20-character floor: only PAT-OAT can match it, so a pattern that is
// dead leaves it unreplaced instead of being masked by PAT-SK.
func oatShort(tag string) string { return Join("s", "k-ant-oa", "t01-") + opaque(tag, 8) }

// q wraps v in double quotes.
func q(v string) string { return `"` + v + `"` }

func f(name, key string, val func() string, text func(v string) string) Form {
	return Form{Name: name, Key: key, Value: val, Text: func() string { return text(val()) }}
}

func cov(patterns []string, forms ...string) Cell {
	return Cell{Covered: true, Patterns: patterns, Forms: forms}
}

func na(reason string) Cell { return Cell{Reason: reason} }

func fp(forms ...string) Cell {
	return Cell{Covered: true, Patterns: []string{FPReplace}, Forms: forms,
		Proof: "the fixture projector replaces the value (internal/upstream/chatgpt/fp tests)"}
}

func ps(p ...string) []string { return p }

// CoverageMatrix is the matrix.
var CoverageMatrix = buildCoverageMatrix()

func buildCoverageMatrix() []Row {
	jwtA := func() string { return jwt("a1") }
	jwtB := func() string { return jwt("b2") }
	jwtC := func() string { return jwt("c3") }
	jwtD := func() string { return jwt("d4") }
	jwtE := func() string { return jwt("e5") }
	jwtF := func() string { return jwt("f6") }
	acct := func(tag string) func() string { return func() string { return uuid(tag) } }

	kAccess := Join(`"access_`, `token"`)
	kRefresh := Join(`"refresh_`, `token"`)
	kID := Join(`"id_`, `token"`)

	rows := []Row{
		{
			ID: "C-1", Title: "access token (JWT)",
			Forms: []Form{
				f("jwt-bare", "", jwtA, func(v string) string { return "token seen: " + v }),
				f("json-access-token", "access_token", jwtB, func(v string) string { return kAccess + ":" + q(v) }),
				f("env-access-token", "access_token", jwtC, func(v string) string { return Join("access_", "token=") + v }),
				f("auth-bearer", "Authorization", jwtD, func(v string) string { return "Authorization: " + Join("Bear", "er ") + v }),
				f("bearer-opaque", "Authorization", func() string { return opaque("br", 32) },
					func(v string) string { return "Authorization: " + Join("Bear", "er ") + v }),
				f("auth-opaque", "Authorization", func() string { return opaque("au", 24) },
					func(v string) string { return "Authorization: " + v }),
			},
			Cells: map[Column]Cell{
				ColRedactorValue: cov(ps("PAT-JWT-R", "PAT-BEARER"), "jwt-bare", "json-access-token", "env-access-token", "auth-bearer", "bearer-opaque"),
				ColRedactorKey:   cov(ps("token", "authorization"), "json-access-token", "env-access-token", "auth-bearer", "bearer-opaque", "auth-opaque"),
				ColSecretScan:    cov(ps("PAT-JWT-S", "PAT-BEARER-SRC"), "jwt-bare", "json-access-token", "env-access-token", "auth-bearer", "bearer-opaque"),
				ColContentScan:   cov(ps("PAT-JWT-S", "PAT-BEARER", "PAT-JSONKEY", "PAT-AUTH-KEY", KeyLayerName), "jwt-bare", "json-access-token", "env-access-token", "auth-bearer", "bearer-opaque", "auth-opaque"),
				ColFP:            fp("jwt-bare", "json-access-token", "env-access-token", "auth-bearer", "bearer-opaque", "auth-opaque"),
			},
		},
		{
			ID: "C-2", Title: "id_token",
			Forms: []Form{
				f("jwt-bare", "", jwtE, func(v string) string { return "claims: " + v }),
				f("json-id-token", "id_token", jwtF, func(v string) string { return kID + ":" + q(v) }),
			},
			Cells: map[Column]Cell{
				ColRedactorValue: cov(ps("PAT-JWT-R"), "jwt-bare", "json-id-token"),
				ColRedactorKey:   cov(ps("token"), "json-id-token"),
				ColSecretScan:    cov(ps("PAT-JWT-S", "PAT-JSONKEY"), "jwt-bare", "json-id-token"),
				ColContentScan:   cov(ps("PAT-JWT-S", "PAT-JSONKEY", KeyLayerName), "jwt-bare", "json-id-token"),
				ColFP:            fp("jwt-bare", "json-id-token"),
			},
		},
		{
			ID: "C-3", Title: "refresh token (opaque, shape Unknown)",
			Forms: []Form{
				f("json-refresh", "refresh_token", func() string { return opaque("rt", 40) }, func(v string) string { return kRefresh + ":" + q(v) }),
				f("env-refresh", "refresh_token", func() string { return opaque("re", 40) }, func(v string) string { return Join("refresh_", "token=") + v }),
			},
			Cells: map[Column]Cell{
				// A bare opaque refresh token has no shape to match (the key
				// layer is the control, and the gateway never holds a refresh
				// token). The redactor's JSON-field rule does match one inside
				// a JSON field of free text, and that rule needs a test that
				// kills it: this is that cell.
				ColRedactorValue: cov(ps("PAT-JSONKEY"), "json-refresh"),
				ColRedactorKey:   cov(ps("token"), "json-refresh", "env-refresh"),
				ColSecretScan:    cov(ps("PAT-JSONKEY"), "json-refresh"),
				ColContentScan:   cov(ps("PAT-JSONKEY", KeyLayerName), "json-refresh", "env-refresh"),
				ColFP:            fp("json-refresh", "env-refresh"),
			},
		},
		{
			ID: "C-4", Title: "account id",
			Forms: []Form{
				f("header-plain", "ChatGPT-Account-ID", acct("ac"), func(v string) string { return Join("ChatGPT-", "Account-ID") + ": " + v }),
				f("json-account-id", "account_id", acct("ad"), func(v string) string { return Join(`"account_`, `id"`) + ":" + q(v) }),
				f("json-chatgpt-acct", "chatgpt_account_id", acct("ae"), func(v string) string { return Join(`"chatgpt_`, `account_id"`) + ":" + q(v) }),
				f("go-literal", "", acct("af"), func(v string) string {
					return `h.Set(` + q(Join("ChatGPT-", "Account-ID")) + `, ` + q(v) + `)`
				}),
			},
			Cells: map[Column]Cell{
				ColRedactorValue: na("a UUID pattern in the value layer would also hit upstream-chosen ids that may be UUID-shaped, such as upstream_response_id; request ids are req_ plus 32 hex characters (internal/server/middleware.go), not UUIDs"),
				ColRedactorKey:   cov(ps("accountid", "chatgptaccountid"), "header-plain", "json-account-id", "json-chatgpt-acct"),
				ColSecretScan:    cov(ps("PAT-ACCT-GREP"), "go-literal"),
				ColContentScan:   cov(ps("PAT-ACCT-ART", KeyLayerName), "header-plain", "json-account-id", "json-chatgpt-acct"),
				ColFP:            fp("header-plain", "json-account-id", "json-chatgpt-acct"),
			},
		},
		{
			ID: "C-5", Title: "email",
			Forms: []Form{
				f("json-email", "email", func() string { return opaque("em", 8) + Join("@example", ".test") },
					func(v string) string { return Join(`"em`, `ail"`) + ":" + q(v) }),
			},
			Cells: map[Column]Cell{
				ColRedactorValue: na("noisy as a value pattern; the key layer is the control, and the gateway never decodes an id_token"),
				ColRedactorKey:   cov(ps("email"), "json-email"),
				ColSecretScan:    na("the gateway never holds an email"),
				ColContentScan:   cov(ps("PAT-EMAIL-ART", KeyLayerName), "json-email"),
				ColFP:            fp("json-email"),
			},
		},
		{
			ID: "C-6", Title: "sk- keys, including sk-ant-oat",
			Forms: []Form{
				f("sk-bare", "", func() string { return skKey("s1") }, func(v string) string { return "key seen " + v }),
				f("sk-oat", "", func() string { return oatKey("s2") }, func(v string) string { return "token seen " + v }),
				f("sk-oat-short", "", func() string { return oatShort("s5") }, func(v string) string { return "short token seen " + v }),
				f("xapikey-sk", "x-api-key", func() string { return skKey("s3") }, func(v string) string { return "x-api-key: " + v }),
				f("env-openai", "OPENAI_API_KEY", func() string { return skKey("s4") }, func(v string) string { return "OPENAI_API_KEY=" + v }),
				f("xapikey-opaque", "x-api-key", func() string { return opaque("xo", 28) }, func(v string) string { return "x-api-key: " + v }),
			},
			Negatives: []Negative{{
				Form: Form{Name: "hyphenated-word", Value: func() string { return "risk-management-queue-handler-name-x" },
					Text: func() string { return "route risk-management-queue-handler-name-x ready" }},
				Columns: []Column{ColRedactorValue, ColSecretScan, ColContentScan},
			}},
			Cells: map[Column]Cell{
				ColRedactorValue: cov(ps("PAT-SK", "PAT-OAT"), "sk-bare", "sk-oat", "sk-oat-short", "xapikey-sk", "env-openai"),
				ColRedactorKey:   cov(ps("apikey"), "xapikey-sk", "env-openai", "xapikey-opaque"),
				ColSecretScan:    cov(ps("PAT-SK", "PAT-OAT"), "sk-bare", "sk-oat", "sk-oat-short", "xapikey-sk", "env-openai"),
				ColContentScan:   cov(ps("PAT-SK", "PAT-OAT", "PAT-XAPI-KEY", KeyLayerName), "sk-bare", "sk-oat", "sk-oat-short", "xapikey-sk", "env-openai", "xapikey-opaque"),
				ColFP:            fp("sk-bare", "sk-oat", "xapikey-sk", "env-openai", "xapikey-opaque"),
			},
		},
		{
			ID: "C-7", Title: "Ollama placeholder",
			Cells: map[Column]Cell{
				ColRedactorValue: na("not a secret: a fixed constant, never client-derived"),
				ColRedactorKey:   na("not a secret: a fixed constant, never client-derived"),
				ColSecretScan:    na("not a secret: a fixed constant, never client-derived"),
				ColContentScan:   na("not a secret: a fixed constant, never client-derived"),
				ColFP:            na("not a secret"),
			},
		},
		{
			ID: "C-8", Title: "Mode 1 key values",
			Forms: []Form{
				f("env-keys", "GATEWAY_API_KEYS", func() string { return opaque("gk", 24) }, func(v string) string { return "GATEWAY_API_KEYS=" + v }),
			},
			Cells: map[Column]Cell{
				ColRedactorValue: na("a configured key has no fixed shape, so it is not shape-matchable"),
				ColRedactorKey:   cov(ps("apikey"), "env-keys"),
				ColSecretScan:    na("a configured key has no fixed shape; the content scan covers the env form"),
				ColContentScan:   cov(ps("PAT-KEYS-ENV", KeyLayerName), "env-keys"),
				ColFP:            na("no keys appear in captures"),
			},
		},
		{
			ID: "C-9", Title: "PEM private key",
			Forms: []Form{
				f("pem-header", "", pemHead, func(v string) string { return v }),
			},
			Cells: map[Column]Cell{
				ColRedactorValue: na("a PEM block is not a redactor concern; coverage is by the scans"),
				ColRedactorKey:   na("a PEM block is not a redactor concern; coverage is by the scans"),
				ColSecretScan:    cov(ps("PAT-PEM"), "pem-header"),
				ColContentScan:   cov(ps("PAT-PEM"), "pem-header"),
				ColFP:            fp("pem-header"),
			},
		},
		{
			ID: "C-10", Title: "AWS access key id",
			Forms: []Form{
				f("akia", "", func() string { return akiaKey("ak") }, func(v string) string { return "id " + v }),
			},
			Cells: map[Column]Cell{
				ColRedactorValue: na("the gateway holds no AWS credential, so the redactor has no use for the shape; the scans still catch it"),
				ColRedactorKey:   na("the gateway holds no AWS credential, so the redactor has no use for the shape; the scans still catch it"),
				ColSecretScan:    cov(ps("PAT-AKIA"), "akia"),
				ColContentScan:   cov(ps("PAT-AKIA"), "akia"),
				ColFP:            fp("akia"),
			},
		},
		{
			ID: "C-11", Title: "generic opaque value",
			Forms: []Form{
				f("opaque-secret-key", "client_secret", func() string { return opaque("os", 40) }, func(v string) string { return Join("client_", "secret=") + v }),
				f("opaque-password-key", "password", func() string { return opaque("op", 40) }, func(v string) string { return Join("pass", "word=") + v }),
			},
			Cells: map[Column]Cell{
				ColRedactorValue: na("an opaque-value heuristic is not implemented; a 40-character value under a free-text key is not shape-matchable"),
				ColRedactorKey:   cov(ps("secret", "password"), "opaque-secret-key", "opaque-password-key"),
				ColSecretScan:    na("no fixed shape: the key layer is the control"),
				ColContentScan:   na("no fixed shape; the content-scan key layer fires only on its listed fragments"),
				ColFP:            fp("opaque-secret-key", "opaque-password-key"),
			},
		},
		{
			ID: "C-12", Title: "seal",
			Forms: []Form{
				f("seal-bare", "", func() string { return sealVal("sl") }, func(v string) string { return "seal " + v }),
				f("json-signature", "signature", func() string { return sealVal("sg") }, func(v string) string { return Join(`"signa`, `ture"`) + ":" + q(v) }),
			},
			Cells: map[Column]Cell{
				ColRedactorValue: na("a seal is never logged at any level"),
				ColRedactorKey:   cov(ps("signature"), "json-signature"),
				ColSecretScan:    cov(ps("PAT-SEAL"), "seal-bare", "json-signature"),
				ColContentScan:   cov(ps("PAT-SEAL", KeyLayerName), "seal-bare", "json-signature"),
				ColFP:            na("raw captures hold upstream items, never seals"),
			},
		},
		{
			ID: "C-13", Title: "encrypted_content",
			Forms: []Form{
				f("json-enc", "encrypted_content", func() string { return opaque("en", 48) }, func(v string) string { return Join(`"encrypted_`, `content"`) + ":" + q(v) }),
			},
			Negatives: []Negative{{
				Form: Form{Name: "synthetic-marker", Key: "encrypted_content",
					Value: func() string { return SyntheticMarker + opaque("", 20) },
					Text: func() string {
						return Join(`"encrypted_`, `content"`) + ":" + q(SyntheticMarker+opaque("", 20))
					}},
				Columns: []Column{ColSecretScan, ColContentScan},
			}},
			Cells: map[Column]Cell{
				ColRedactorValue: na("encrypted_content is never logged at any level"),
				ColRedactorKey:   cov(ps("encryptedcontent"), "json-enc"),
				ColSecretScan:    cov(ps("PAT-ENC"), "json-enc"),
				ColContentScan:   cov(ps("PAT-ENC", KeyLayerName), "json-enc"),
				ColFP: Cell{Covered: true, Patterns: []string{FPReplace}, Forms: []string{"json-enc"},
					Proof: "replaced by the synthetic-marker form (internal/upstream/chatgpt/fp tests)"},
			},
		},
	}
	return rows
}
