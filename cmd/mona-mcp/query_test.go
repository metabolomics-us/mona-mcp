package main

import (
	"context"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

func TestPlanBuildsTheVerifiedQueryForEachParameter(t *testing.T) {
	cases := []struct {
		p    searchParams
		want string
	}{
		{searchParams{InchiKey: "ryyvlzvuvijvgh-uhfffaoysa-n"}, "compound.inchiKey:'RYYVLZVUVIJVGH-UHFFFAOYSA-N'"},
		{searchParams{Splash: "splash10-01p9-0900000000-c13f5d64017762ce8009"}, "splash.splash:'splash10-01p9-0900000000-c13f5d64017762ce8009'"},
		{searchParams{CAS: "58-08-2"}, "compound.metaData.name:'cas' and compound.metaData.value:'58-08-2'"},
		{searchParams{Formula: "C8H10N4O2"}, "compound.metaData.name:'molecular formula' and compound.metaData.value:'C8H10N4O2'"},
		{searchParams{ID: "CCMSLIB00000077204"}, "id:'CCMSLIB00000077204'"},
		{searchParams{Name: "caffeine"}, "(compound.names.name:'caffeine' or compound.names.name:'Caffeine' or compound.names.name:'CAFFEINE')"},
		{searchParams{NameContains: "glucose"}, "compound.names.name~'*glucose*'"},
		{searchParams{IonMode: "Positive"}, "metaData.name:'ionization mode' and metaData.value:'positive'"},
		{searchParams{MSLevel: "ms2"}, "metaData.name:'ms level' and metaData.value:'MS2'"},
		{searchParams{Tag: "LC-MS", Library: "MassBank"}, "library.library:'MassBank' and tags.text:'LC-MS'"},
		{searchParams{Name: "2'-deoxyadenosine"}, `(compound.names.name:'2\'-deoxyadenosine' or compound.names.name:'2\'-DEOXYADENOSINE')`},
	}
	for _, c := range cases {
		got, err := planSearch(c.p)
		if err != nil {
			t.Errorf("%+v: unexpected error %v", c.p, err)
			continue
		}
		if got.Route != "search" || got.Query != c.want {
			t.Errorf("%+v:\n got  %s %q\n want search %q", c.p, got.Route, got.Query, c.want)
		}
	}
}

func TestPlanRoutesPlainTextByShape(t *testing.T) {
	cases := map[string]plannedQuery{
		"RYYVLZVUVIJVGH-UHFFFAOYSA-N": {"search", "compound.inchiKey:'RYYVLZVUVIJVGH-UHFFFAOYSA-N'"},
		"58-08-2":                     {"search", "compound.metaData.name:'cas' and compound.metaData.value:'58-08-2'"},
		"splash10-01p9-0900000000-c13f5d64017762ce8009": {"search", "splash.splash:'splash10-01p9-0900000000-c13f5d64017762ce8009'"},
		"caffeine":     {"keyword", "caffeine"},
		"2-octanamine": {"keyword", "2-octanamine"},
	}
	for in, want := range cases {
		got, err := planSearch(searchParams{Query: in})
		if err != nil || got != want {
			t.Errorf("%q: got %+v, %v; want %+v", in, got, err, want)
		}
	}
}

// Every one of these reached MoNA's production log on 2026-12-09 as a 400/500
// (or a silent 0). None may be sent any more; each must come back with advice.
func TestPlanRejectsTheBadQueriesSeenInProduction(t *testing.T) {
	cases := map[string]string{
		`compound.metaData=q='name=="CAS" and value=="58-08-2"'`:                       "OLD MoNA query syntax",
		`compound.metaData=q='name=="molecular formula" and value=match=".*C8H19N.*"'`: "OLD MoNA query syntax",
		`tags.text=="PFP NP library"`:                                                  "OLD MoNA query syntax",
		`tags=q='text=="EMBL-MCF"'`:                                                    "OLD MoNA query syntax",
		`exists(compound.metaData.name:'CAS')`:                                         "OLD MoNA query syntax",
		`splash.splash=splash10-01p9-0900000000-c13f5d64017762ce8009`:                  "unexpected character",
		`id=CCMSLIB00000077204`:                                                        "unexpected character",
		`compound.inchiKey`:                                                            "expected an operator",
		`compound.names.name:"caffeine"`:                                               "double quotes",
		`compound.name:'caffeine'`:                                                     "unknown field",
		`compound.metaData.value:'58-08-2'`:                                            "needs a compound.metaData.name",
		`metaData.name:'ionization mode' and metaData.value:'positive' and metaData.name:'ms level'`: "ONE metadata row",
		`not tags.text:'LC-MS'`:                            "'not' is not supported",
		`tags.text!'LC-MS'`:                                "multi-valued",
		`compound.names.name:'caffeine' tags.text:'LC-MS'`: "join conditions",
		`(compound.names.name:'caffeine'`:                  "missing ')'",
		`compound.names.name:'caffeine`:                    "unterminated string",
	}
	for q, want := range cases {
		_, err := planSearch(searchParams{Query: q})
		if err == nil {
			t.Errorf("%q was accepted; it must be rejected", q)
			continue
		}
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q: error %q does not mention %q", q, err, want)
		}
	}
}

func TestPlanRejectsCombinationsThatAlwaysYieldZero(t *testing.T) {
	for _, p := range []searchParams{
		{CAS: "58-08-2", Formula: "C8H10N4O2"},
		{IonMode: "positive", MSLevel: "MS2"},
		{Query: "compound.names.name:'x'", Name: "x"},
		{},
		{InchiKey: "RYYVLZVUVIJVGH"},
		{CAS: "caffeine"},
		{IonMode: "both"},
	} {
		if _, err := planSearch(p); err == nil {
			t.Errorf("%+v was accepted", p)
		}
	}
}

// A rejected query must never reach the network: the client here points at a
// closed port, so any upstream attempt would surface as a connection error
// instead of the planner's advice.
func TestRejectedQueryIsNeverSentUpstream(t *testing.T) {
	tools := &Tools{client: closedPortClient(t)}
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]interface{}{"query": `compound.metaData=q='name=="CAS" and value=="58-08-2"'`}
	for _, h := range []func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error){tools.searchSpectra, tools.searchCount} {
		res, err := h(context.Background(), req)
		if err != nil || !res.IsError {
			t.Fatalf("want a tool error, got %+v %v", res, err)
		}
		txt := res.Content[0].(mcp.TextContent).Text
		if !strings.Contains(txt, "OLD MoNA query syntax") || strings.Contains(txt, "connect") {
			t.Errorf("rejection must come from the planner, not the network: %q", txt)
		}
	}
}

// Every query form the builder can emit, and every whitelisted field, must be
// accepted by production MoNA — and return the counts verified by hand.
func TestBuiltQueriesAreAcceptedByRealMoNA(t *testing.T) {
	if testing.Short() {
		t.Skip("talks to mona.fiehnlab.ucdavis.edu")
	}
	c := NewMonaClient()
	cases := []struct {
		p       searchParams
		atLeast int64
	}{
		{searchParams{InchiKey: "RYYVLZVUVIJVGH-UHFFFAOYSA-N"}, 100},
		{searchParams{CAS: "58-08-2"}, 50},
		{searchParams{Formula: "C8H10N4O2"}, 100},
		{searchParams{Name: "caffeine"}, 100},
		{searchParams{Splash: "splash10-01p9-0900000000-c13f5d64017762ce8009"}, 1},
		{searchParams{ID: "CCMSLIB00000077204"}, 1},
		{searchParams{InchiKey: "RYYVLZVUVIJVGH-UHFFFAOYSA-N", IonMode: "positive"}, 50},
		{searchParams{InchiKey: "RYYVLZVUVIJVGH-UHFFFAOYSA-N", MSLevel: "MS2"}, 50},
		{searchParams{InchiKey: "RYYVLZVUVIJVGH-UHFFFAOYSA-N", Tag: "LC-MS", Library: "MassBank"}, 1},
		{searchParams{Query: "compound.inchiKey:'RYYVLZVUVIJVGH-UHFFFAOYSA-N' and compound.classification.name:'class'"}, 100},
		{searchParams{Name: "2'-deoxyadenosine"}, 1},
	}
	for _, tc := range cases {
		plan, err := planSearch(tc.p)
		if err != nil {
			t.Fatalf("%+v: %v", tc.p, err)
		}
		n, capped, err := c.SearchCount(context.Background(), plan.Query)
		if err != nil {
			t.Errorf("MoNA rejected %q: %v", plan.Query, err)
			continue
		}
		if capped || n < tc.atLeast {
			t.Errorf("%q: count %d (capped=%v), want >= %d", plan.Query, n, capped, tc.atLeast)
		}
	}
}
