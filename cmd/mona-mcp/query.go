package main

// Query building and validation for MoNA's current REST API.
//
// MoNA's /rest/spectra/search takes a Spring-filter (spring-filter 2.x)
// expression. Callers — mostly LLM agents — kept sending the OLD MoNA API's
// RSQL dialect (compound.metaData=q='name=="CAS" and value=="58-08-2"',
// tags.text=="x", =match=, exists(...)), bare text, unquoted values and invented
// field paths. The backend rejects those with 400/500, or worse, answers 0. So
// mona-mcp no longer forwards a query it has not checked:
//
//   - Structured parameters (name, inchikey, splash, cas, formula, ...) are
//     turned into the exact Spring-filter forms below, each verified against
//     production on 2026-12-09 and backed by an index (fast: 30–200 ms).
//   - A raw `query` is tokenised and checked against the Spring-filter grammar
//     and a whitelist of field paths that work. Old RSQL is rejected with the
//     equivalent correct form in the error.
//   - Plain text is routed by shape: an InChIKey, SPLASH or CAS number becomes
//     the exact indexed lookup; anything else goes to /rest/spectra/keyword.
//
// THE METADATA TRAP. MoNA joins compound.metaData (and spectrum metaData) ONCE
// per query, so every .name/.value condition on one collection must hold for
// the SAME metadata row. Two different names on one collection
// (metaData.name:'ionization mode' and metaData.name:'ms level') can never
// match and MoNA silently answers 0 — verified 2026-12-09. Such queries are
// refused, not sent.

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// Field paths that work on production. Anything else is refused.
var allowedPaths = map[string]string{
	"id":                            "spectrum id, e.g. id:'CCMSLIB00000077204'",
	"compound.names.name":           "compound name (exact and case-sensitive with ':', pattern with '~')",
	"compound.inchiKey":             "full InChIKey, exact",
	"compound.metaData.name":        "compound metadata name, e.g. 'cas', 'molecular formula', 'total exact mass'",
	"compound.metaData.value":       "compound metadata value (only together with compound.metaData.name)",
	"metaData.name":                 "spectrum metadata name, e.g. 'ionization mode', 'ms level', 'instrument type'",
	"metaData.value":                "spectrum metadata value (only together with metaData.name)",
	"splash.splash":                 "full SPLASH, exact",
	"tags.text":                     "spectrum tag, e.g. 'LC-MS', 'GC-MS', 'MassBank'",
	"library.library":               "library name, e.g. 'MassBank'",
	"compound.classification.name":  "ClassyFire level name, e.g. 'class'",
	"compound.classification.value": "ClassyFire value (only together with compound.classification.name)",
}

// metadata collections whose name/value conditions share one joined row.
var metadataCollections = []string{"compound.metaData", "metaData", "compound.classification"}

var (
	inchiKeyRe = regexp.MustCompile(`^[A-Z]{14}-[A-Z]{10}-[A-Z]$`)
	splashRe   = regexp.MustCompile(`^splash10-[a-z0-9]{4}-[a-z0-9]{10}-[a-z0-9]{20}$`)
	casRe      = regexp.MustCompile(`^[0-9]{2,7}-[0-9]{2}-[0-9]$`)
	msLevelRe  = regexp.MustCompile(`^MS[1-9]$`)
)

// searchParams are the structured inputs of mona_search_spectra/count.
type searchParams struct {
	Query        string
	Name         string
	NameContains string
	InchiKey     string
	Splash       string
	CAS          string
	Formula      string
	ID           string
	Library      string
	Tag          string
	IonMode      string
	MSLevel      string
}

func paramsFromArgs(args map[string]interface{}) searchParams {
	s := func(k string) string { v, _ := args[k].(string); return strings.TrimSpace(v) }
	return searchParams{
		Query: s("query"), Name: s("name"), NameContains: s("name_contains"),
		InchiKey: s("inchikey"), Splash: s("splash"), CAS: s("cas"), Formula: s("formula"),
		ID: s("id"), Library: s("library"), Tag: s("tag"), IonMode: s("ion_mode"), MSLevel: s("ms_level"),
	}
}

func (p searchParams) structured() bool {
	return p.Name != "" || p.NameContains != "" || p.InchiKey != "" || p.Splash != "" || p.CAS != "" ||
		p.Formula != "" || p.ID != "" || p.Library != "" || p.Tag != "" || p.IonMode != "" || p.MSLevel != ""
}

// plannedQuery is what will be sent: route "search" (Spring filter) or
// "keyword" (free text).
type plannedQuery struct {
	Route string
	Query string
}

// quote renders a Spring-filter string literal. A backslash escapes a quote
// (verified: 'x\'y' works; doubled quotes and double quotes are syntax errors).
func quote(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	return "'" + strings.ReplaceAll(v, "'", `\'`) + "'"
}

// nameVariants returns the distinct spellings tried for an exact name: MoNA
// stores names case-sensitively ("caffeine" 6 spectra, "Caffeine" 108).
func nameVariants(n string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	add(n)
	add(strings.ToLower(n))
	r := []rune(strings.ToLower(n))
	r[0] = unicode.ToUpper(r[0])
	add(string(r))
	add(strings.ToUpper(n))
	return out
}

// planSearch turns the tool arguments into exactly one upstream query, or an
// error telling the caller how to ask correctly.
func planSearch(p searchParams) (plannedQuery, error) {
	if p.Query != "" && p.structured() {
		return plannedQuery{}, fmt.Errorf("give either query or the structured parameters (name, inchikey, splash, cas, formula, id, library, tag, ion_mode, ms_level), not both")
	}
	if p.Query != "" {
		return planRaw(p.Query)
	}
	if !p.structured() {
		return plannedQuery{}, fmt.Errorf("nothing to search for: give a structured parameter such as name, inchikey, splash or cas, or a query")
	}

	var parts []string
	if p.ID != "" {
		parts = append(parts, "id:"+quote(p.ID))
	}
	if p.InchiKey != "" {
		k := strings.ToUpper(p.InchiKey)
		if !inchiKeyRe.MatchString(k) {
			return plannedQuery{}, fmt.Errorf("inchikey %q is not a full InChIKey (14-10-1 letters, e.g. RYYVLZVUVIJVGH-UHFFFAOYSA-N); for a partial key search by name instead", p.InchiKey)
		}
		parts = append(parts, "compound.inchiKey:"+quote(k))
	}
	if p.Splash != "" {
		if !splashRe.MatchString(p.Splash) {
			return plannedQuery{}, fmt.Errorf("splash %q is not a full SPLASH (splash10-xxxx-xxxxxxxxxx-xxxxxxxxxxxxxxxxxxxx)", p.Splash)
		}
		parts = append(parts, "splash.splash:"+quote(p.Splash))
	}
	if p.Name != "" {
		var alts []string
		for _, v := range nameVariants(p.Name) {
			alts = append(alts, "compound.names.name:"+quote(v))
		}
		if len(alts) == 1 {
			parts = append(parts, alts[0])
		} else {
			parts = append(parts, "("+strings.Join(alts, " or ")+")")
		}
	}
	if p.NameContains != "" {
		parts = append(parts, "compound.names.name~"+quote("*"+p.NameContains+"*"))
	}
	if p.CAS != "" && p.Formula != "" {
		return plannedQuery{}, fmt.Errorf("cas and formula cannot be combined: both are compound metadata and MoNA matches them against one metadata row, which always yields 0; search by cas alone (it implies the formula)")
	}
	if p.CAS != "" {
		if !casRe.MatchString(p.CAS) {
			return plannedQuery{}, fmt.Errorf("cas %q is not a CAS number (e.g. 58-08-2)", p.CAS)
		}
		parts = append(parts, "compound.metaData.name:'cas' and compound.metaData.value:"+quote(p.CAS))
	}
	if p.Formula != "" {
		parts = append(parts, "compound.metaData.name:'molecular formula' and compound.metaData.value:"+quote(p.Formula))
	}
	if p.IonMode != "" && p.MSLevel != "" {
		return plannedQuery{}, fmt.Errorf("ion_mode and ms_level cannot be combined: both are spectrum metadata and MoNA matches them against one metadata row, which always yields 0; filter by one and read the other from the results' metaData")
	}
	if p.IonMode != "" {
		m := strings.ToLower(p.IonMode)
		if m != "positive" && m != "negative" {
			return plannedQuery{}, fmt.Errorf("ion_mode must be positive or negative, got %q", p.IonMode)
		}
		parts = append(parts, "metaData.name:'ionization mode' and metaData.value:"+quote(m))
	}
	if p.MSLevel != "" {
		l := strings.ToUpper(p.MSLevel)
		if !msLevelRe.MatchString(l) {
			return plannedQuery{}, fmt.Errorf("ms_level must look like MS1, MS2, ..., got %q", p.MSLevel)
		}
		parts = append(parts, "metaData.name:'ms level' and metaData.value:"+quote(l))
	}
	if p.Library != "" {
		parts = append(parts, "library.library:"+quote(p.Library))
	}
	if p.Tag != "" {
		parts = append(parts, "tags.text:"+quote(p.Tag))
	}
	q := strings.Join(parts, " and ")
	if err := validateFilter(q); err != nil { // the builder must only emit valid filters
		return plannedQuery{}, fmt.Errorf("internal: built an invalid query %q: %v", q, err)
	}
	return plannedQuery{Route: "search", Query: q}, nil
}

// planRaw handles a caller-written query: plain text by shape, filters by validation.
func planRaw(q string) (plannedQuery, error) {
	if isPlainText(q) {
		t := strings.TrimSpace(q)
		if _, isField := allowedPaths[t]; isField {
			return plannedQuery{}, fmt.Errorf("expected an operator and a value after %s, e.g. %s:'...'", t, t)
		}
		switch {
		case inchiKeyRe.MatchString(strings.ToUpper(t)):
			return plannedQuery{Route: "search", Query: "compound.inchiKey:" + quote(strings.ToUpper(t))}, nil
		case splashRe.MatchString(t):
			return plannedQuery{Route: "search", Query: "splash.splash:" + quote(t)}, nil
		case casRe.MatchString(t):
			return plannedQuery{Route: "search", Query: "compound.metaData.name:'cas' and compound.metaData.value:" + quote(t)}, nil
		}
		return plannedQuery{Route: "keyword", Query: t}, nil
	}
	if hint := legacyHint(q); hint != "" {
		return plannedQuery{}, fmt.Errorf("this is the OLD MoNA query syntax, which the current API rejects. %s Easier: use the structured parameters (name, inchikey, splash, cas, formula, id, library, tag, ion_mode, ms_level)", hint)
	}
	if err := validateFilter(q); err != nil {
		return plannedQuery{}, err
	}
	return plannedQuery{Route: "search", Query: q}, nil
}

// legacyHint recognises the old RSQL dialect and says what to write instead.
func legacyHint(q string) string {
	switch {
	case strings.Contains(q, "=q="):
		return "Nested '=q=' filters do not exist; write a name/value pair, e.g. compound.metaData.name:'cas' and compound.metaData.value:'58-08-2' (metadata names are lower-case as stored: 'cas', 'molecular formula')."
	case strings.Contains(q, "=match=") || strings.Contains(q, "=like="):
		return "Pattern matches use '~' with * wildcards, e.g. compound.names.name~'*glucose*'."
	case regexp.MustCompile(`=[a-z]+=`).MatchString(q):
		return "RSQL operators (=in=, =ge=, ...) are not supported; use ':' (equals), '!' (not equals), '~' (pattern), '>', '<', '>:', '<:'."
	case strings.Contains(q, "=="):
		return "Equality is ':' not '==', and values are single-quoted, e.g. tags.text:'LC-MS'."
	case strings.Contains(strings.ReplaceAll(q, " ", ""), "exists("):
		return "exists(...) is not supported; compare the fields directly, e.g. compound.metaData.name:'cas' and compound.metaData.value:'58-08-2'."
	}
	return ""
}

// --- Spring-filter tokeniser and validator ---------------------------------

type tokKind int

const (
	tPath tokKind = iota
	tOp
	tString
	tNumber
	tAnd
	tOr
	tNot
	tLParen
	tRParen
)

type token struct {
	kind tokKind
	text string
	pos  int
}

var ops = []string{">:", "<:", ":", "!", "~", ">", "<"}

func tokenize(q string) ([]token, error) {
	var toks []token
	i := 0
	for i < len(q) {
		c := q[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n':
			i++
		case c == '(':
			toks = append(toks, token{tLParen, "(", i})
			i++
		case c == ')':
			toks = append(toks, token{tRParen, ")", i})
			i++
		case c == '\'':
			j := i + 1
			var b strings.Builder
			for ; j < len(q); j++ {
				if q[j] == '\\' && j+1 < len(q) {
					b.WriteByte(q[j+1])
					j++
					continue
				}
				if q[j] == '\'' {
					break
				}
				b.WriteByte(q[j])
			}
			if j >= len(q) {
				return nil, fmt.Errorf("unterminated string starting at position %d (escape a quote inside a value as \\')", i)
			}
			toks = append(toks, token{tString, b.String(), i})
			i = j + 1
		case c == '"':
			return nil, fmt.Errorf("double quotes are not valid at position %d: values are single-quoted, e.g. compound.names.name:'caffeine'", i)
		case c >= '0' && c <= '9' || c == '-' || c == '.':
			j := i + 1
			for j < len(q) && (q[j] >= '0' && q[j] <= '9' || q[j] == '.' || q[j] == 'e' || q[j] == 'E' || q[j] == '-') {
				j++
			}
			toks = append(toks, token{tNumber, q[i:j], i})
			i = j
		case unicode.IsLetter(rune(c)) || c == '_':
			j := i + 1
			for j < len(q) && (unicode.IsLetter(rune(q[j])) || unicode.IsDigit(rune(q[j])) || q[j] == '_' || q[j] == '.') {
				j++
			}
			w := q[i:j]
			switch strings.ToLower(w) {
			case "and":
				toks = append(toks, token{tAnd, w, i})
			case "or":
				toks = append(toks, token{tOr, w, i})
			case "not":
				toks = append(toks, token{tNot, w, i})
			default:
				toks = append(toks, token{tPath, w, i})
			}
			i = j
		default:
			matched := false
			for _, op := range ops {
				if strings.HasPrefix(q[i:], op) {
					toks = append(toks, token{tOp, op, i})
					i += len(op)
					matched = true
					break
				}
			}
			if !matched {
				return nil, fmt.Errorf("unexpected character %q at position %d", c, i)
			}
		}
	}
	return toks, nil
}

type comparison struct {
	path, op string
}

// validateFilter checks q against: expr := term ((and|or) term)* ;
// term := not? ( '(' expr ')' | path op value ) ; value := 'string' | number.
func validateFilter(q string) error {
	toks, err := tokenize(q)
	if err != nil {
		return err
	}
	if len(toks) == 0 {
		return fmt.Errorf("empty query")
	}
	var cmps []comparison
	pos := 0
	var expr, term func() error
	expr = func() error {
		if err := term(); err != nil {
			return err
		}
		for pos < len(toks) && (toks[pos].kind == tAnd || toks[pos].kind == tOr) {
			pos++
			if err := term(); err != nil {
				return err
			}
		}
		return nil
	}
	term = func() error {
		if pos < len(toks) && toks[pos].kind == tNot {
			return fmt.Errorf("'not' is not supported: on multi-valued fields (names, tags, metadata) MoNA negates per joined row and returns wrong, duplicated counts (verified 2026-12-09); filter positively instead")
		}
		if pos >= len(toks) {
			return fmt.Errorf("query ends where a condition was expected")
		}
		t := toks[pos]
		if t.kind == tLParen {
			pos++
			if err := expr(); err != nil {
				return err
			}
			if pos >= len(toks) || toks[pos].kind != tRParen {
				return fmt.Errorf("missing ')' for '(' at position %d", t.pos)
			}
			pos++
			return nil
		}
		if t.kind != tPath {
			return fmt.Errorf("expected a field such as compound.names.name at position %d, found %q (bare text is not a filter; pass it without filter syntax for a keyword search)", t.pos, t.text)
		}
		if _, ok := allowedPaths[t.text]; !ok {
			return fmt.Errorf("unknown field %q; supported fields: %s", t.text, strings.Join(sortedPaths(), ", "))
		}
		pos++
		if pos >= len(toks) || toks[pos].kind != tOp {
			return fmt.Errorf("expected an operator after %s (':' equals, '!' not equals, '~' pattern, '>', '<', '>:', '<:')", t.text)
		}
		op := toks[pos].text
		pos++
		if pos >= len(toks) || (toks[pos].kind != tString && toks[pos].kind != tNumber) {
			return fmt.Errorf("expected a single-quoted value after %s%s, e.g. %s%s'caffeine'", t.text, op, t.text, op)
		}
		pos++
		if op == "!" && multiValued(t.text) {
			return fmt.Errorf("'!' on %s is not supported: it is multi-valued, so MoNA matches any OTHER value and returns wrong, duplicated results; filter positively instead", t.text)
		}
		cmps = append(cmps, comparison{t.text, op})
		return nil
	}
	if err := expr(); err != nil {
		return err
	}
	if pos != len(toks) {
		return fmt.Errorf("unexpected %q at position %d (join conditions with 'and' / 'or')", toks[pos].text, toks[pos].pos)
	}
	return checkMetadata(cmps)
}

// checkMetadata enforces the metadata trap rules (see file comment).
func checkMetadata(cmps []comparison) error {
	for _, coll := range metadataCollections {
		names, values := 0, 0
		for _, c := range cmps {
			if c.path == coll+".name" {
				names++
			}
			if c.path == coll+".value" {
				values++
			}
		}
		if names > 1 {
			return fmt.Errorf("%s.name appears %d times: MoNA matches all %s conditions against ONE metadata row, so two different names always give 0 results; use one name/value pair per query", coll, names, coll)
		}
		if values > 0 && names == 0 {
			return fmt.Errorf("%s.value needs a %s.name in the same query (e.g. %s.name:'cas' and %s.value:'58-08-2'); a value alone is unindexed and times out", coll, coll, coll, coll)
		}
	}
	return nil
}

// multiValued reports whether a spectrum can have several values for path.
func multiValued(path string) bool {
	switch path {
	case "id", "compound.inchiKey", "splash.splash", "library.library":
		return false
	}
	return true
}

func sortedPaths() []string {
	out := make([]string, 0, len(allowedPaths))
	for p := range allowedPaths {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// queryHelp is the shared tool documentation for the query parameters.
const queryHelp = "Prefer the structured parameters; mona-mcp builds the correct current-API query from them. " +
	"A raw query must be a Spring-filter expression: field:'value' (equals), field~'*pattern*', field>'x', joined with and/or and parentheses; values single-quoted, escape a quote as \\'. " +
	"Fields: id, compound.names.name, compound.inchiKey, compound.metaData.name/value (names as stored: 'cas', 'molecular formula', 'total exact mass'), metaData.name/value ('ionization mode', 'ms level', 'instrument type'), splash.splash, tags.text, library.library, compound.classification.name/value. " +
	"At most ONE name/value pair per metadata collection (two always match nothing). Old MoNA syntax (==, =q=, =match=, exists()) is rejected. " +
	"Plain text without filter syntax is a keyword search; a bare InChIKey, SPLASH or CAS number is looked up exactly."
