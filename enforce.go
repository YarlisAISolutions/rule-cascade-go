package rulecascade

import (
	"fmt"
	"sort"
	"strings"
)

// RuleViolationType is the problem type of a denied operation (RFC 9457).
const RuleViolationType = "urn:rule-cascade:rule-violation"

// ViolationProblem is the answer to a denied operation: RFC 9457 problem details with the evaluation
// the caller may see (see ClientView), sent with status 422 and Content-Type application/problem+json.
// The same shape in every runtime.
type ViolationProblem struct {
	Type       string  `json:"type"`
	Title      string  `json:"title"`
	Status     int     `json:"status"`
	Detail     string  `json:"detail"`
	Evaluation *Result `json:"evaluation"`
}

// RuleDeniedCode is the code of the one finding that stands for the blocking findings of rules not
// on the client channel.
const RuleDeniedCode = "RULE-DENIED"

// ClientView returns the evaluation as the caller may see it (specification section 9): only the
// findings and effects of the rules in clientRules, the ids of the rules on the client channel. A
// left-out blocking finding becomes one RULE-DENIED finding, with no rule and no source. With no
// clientRules no rule is on the client channel. result is not changed.
func ClientView(result *Result, clientRules []string) *Result {
	visible := make(map[string]bool, len(clientRules))
	for _, id := range clientRules {
		visible[id] = true
	}
	shown := *result
	shown.Findings = make([]Finding, 0, len(result.Findings))
	denied := false
	for _, f := range result.Findings {
		if visible[f.Rule] {
			shown.Findings = append(shown.Findings, f)
		} else if f.Blocking {
			denied = true
		}
	}
	if denied {
		shown.Findings = append(shown.Findings, Finding{Code: RuleDeniedCode, Severity: "error", Message: "This operation is not allowed.",
			Fields: []string{}, Blocking: true, Status: "open", Resolution: "none"})
	}
	shown.Effects = make([]Effect, 0, len(result.Effects))
	for _, e := range result.Effects {
		if visible[e.Rule] {
			shown.Effects = append(shown.Effects, e)
		}
	}
	return &shown
}

// ProblemDetails returns the problem details of a denied evaluation. clientRules are the ids of the
// rules on the client channel (RuleSet.ClientRules); findings of other rules are not shown.
func ProblemDetails(result *Result, clientRules []string) ViolationProblem {
	shown := ClientView(result, clientRules)
	var blocking []string
	for _, f := range shown.Findings {
		if f.Blocking {
			blocking = append(blocking, f.Code)
		}
	}
	noun := "findings"
	if len(blocking) == 1 {
		noun = "finding"
	}
	detail := fmt.Sprintf("Denied by %d blocking %s", len(blocking), noun)
	if len(blocking) > 0 {
		detail += ": " + strings.Join(blocking, ", ")
	}
	return ViolationProblem{Type: RuleViolationType, Title: "Business rule violation", Status: 422, Detail: detail + ".", Evaluation: shown}
}

// RuleViolation is the error for an operation the rules deny. Result is the whole evaluation, for the
// server's logs; Problem() is the HTTP answer, which shows only the rules in ClientRules.
type RuleViolation struct {
	Result      *Result
	ClientRules []string
}

func (e *RuleViolation) Error() string { return ProblemDetails(e.Result, e.ClientRules).Detail }

// Problem returns the problem details to send with status 422.
func (e *RuleViolation) Problem() ViolationProblem { return ProblemDetails(e.Result, e.ClientRules) }

// ClientRules returns the ids of the rules on the client channel, sorted: those the client manifest
// contains (specification section 7). A denial's 422 answer shows findings of these rules only.
func (rs *RuleSet) ClientRules() []string {
	var ids []string
	if mf := rs.manifests.obj("client"); mf != nil {
		for _, r := range mf.list("rules") {
			ids = append(ids, asObj(r).str("id"))
		}
	} else {
		for _, r := range rs.manifests.obj("server").list("rules") {
			o := asObj(r)
			if enforcement := orDefault(o, "enforcement", "both"); (enforcement == "client" || enforcement == "both") && o.str("kind") != "action" {
				ids = append(ids, o.str("id"))
			}
		}
	}
	sort.Strings(ids)
	return ids
}

// Enforce evaluates a request like Evaluate and returns the result when it is allowed. A denied
// request returns the result and a *RuleViolation (answer 422 with its Problem); a malformed one a
// *RequestError (answer 400).
func (rs *RuleSet) Enforce(request any, channel string, operators Operators) (*Result, error) {
	result, err := rs.Evaluate(request, channel, operators)
	if err != nil {
		return nil, err
	}
	if !result.Allowed() {
		return result, &RuleViolation{Result: result, ClientRules: rs.ClientRules()}
	}
	return result, nil
}
