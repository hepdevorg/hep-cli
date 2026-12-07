package cli_test

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	chatThreadID  = "50000000-0000-4000-8000-000000000001"
	chatFlowRunID = "60000000-0000-4000-8000-000000000001"
	chatSecretIn  = "registry-hunter2-value"
)

// The approved mockup's commands: two that make changes, one that doesn't.
const chatFlowCommandsJSON = `{"items":[` +
	`{"command":"/flow cut-release","slug":"cut-release","name":"Cut a release",` +
	`"description":"Tags the release branch.\nPublishes the packages.",` +
	`"workflow_id":"70000000-0000-4000-8000-000000000001","version_id":"80000000-0000-4000-8000-000000000006",` +
	`"version_number":6,"side_effects":true,"input_schema":{"type":"object","required":["version","registry_token"],` +
	`"properties":{"version":{"type":"string","title":"Version","pattern":"^\\d+\\.\\d+\\.\\d+$","examples":["0.9.0"]},` +
	`"branch":{"type":"string","title":"Release branch","default":"main","maxLength":200},` +
	`"registry_token":{"type":"string","title":"Registry token","format":"password","writeOnly":true},` +
	`"dry_run":{"type":"boolean","title":"Dry run","default":false}}}},` +
	`{"command":"/flow deploy-preview","slug":"deploy-preview","name":"Deploy preview","description":"",` +
	`"workflow_id":"70000000-0000-4000-8000-000000000002","version_id":"80000000-0000-4000-8000-000000000014",` +
	`"version_number":14,"side_effects":true,"input_schema":{"type":"object","required":["ref","region"],` +
	`"properties":{"ref":{"type":"string","title":"Branch or commit","maxLength":200},` +
	`"region":{"type":"string","title":"Region","enum":["eu-west","us-east"]},` +
	`"ttl_hours":{"type":"integer","title":"Keep it for (hours)","minimum":1,"maximum":72,"default":24},` +
	`"seed_data":{"type":"boolean","title":"Load sample data"}}}},` +
	`{"command":"/flow open-pulls-digest","slug":"open-pulls-digest","name":"Summarize open pull requests",` +
	`"description":"","workflow_id":"70000000-0000-4000-8000-000000000003",` +
	`"version_id":"80000000-0000-4000-8000-000000000003","version_number":3,"side_effects":false,` +
	`"input_schema":null}]}`

type chatFlowLaunch struct {
	Action             string         `json:"action"`
	Slug               string         `json:"slug"`
	Input              map[string]any `json:"input"`
	RequestID          string         `json:"request_id"`
	ConfirmSideEffects bool           `json:"confirm_side_effects"`
}

// chatFlowsServer answers the commands list and records each launch;
// answer picks the launch's reply by its attempt (1-based).
func chatFlowsServer(t *testing.T, f *chatFixture, commands string, answer func(int) *http.Response) *[]chatFlowLaunch {
	t.Helper()

	launches := &[]chatFlowLaunch{}
	f.api = func(r *http.Request) *http.Response {
		channel := "/v1/channels/" + chatChannelID

		switch {
		case r.Method == http.MethodGet && r.URL.Path == channel+"/flows/commands":
			return approvalsAuthReply(http.StatusOK, commands)
		case r.Method == http.MethodGet && r.URL.Path == channel:
			return approvalsAuthReply(http.StatusOK, chatChannelJSON)
		case r.Method == http.MethodPost && r.URL.Path == channel+"/threads/"+chatThreadID+"/flows/runs":
			var launch chatFlowLaunch
			if err := sonic.ConfigStd.NewDecoder(r.Body).Decode(&launch); err != nil {
				t.Errorf("unreadable launch: %v", err)
			}

			*launches = append(*launches, launch)

			return answer(len(*launches))
		}

		t.Errorf("unexpected Chat request %s %s", r.Method, r.URL.Path)

		return approvalsAuthReply(http.StatusNotFound, `{}`)
	}

	return launches
}

func chatFlowCreated(int) *http.Response {
	return approvalsAuthReply(http.StatusCreated, `{"run_id":"`+chatFlowRunID+`","status":"queued",`+
		`"workflow_id":"70000000-0000-4000-8000-000000000001","version_id":"80000000-0000-4000-8000-000000000006",`+
		`"slug":"cut-release"}`)
}

func chatFlowArgs(slug string, extra ...string) []string {
	return append([]string{"--workspace", chatWorkspace, "flows", "run", chatChannelID, chatThreadID, slug}, extra...)
}

func TestChatFlowsListShowsTheChannelsCommands(t *testing.T) {
	f := newChatFixture(t)
	f.login()
	chatFlowsServer(t, f, chatFlowCommandsJSON, chatFlowCreated)

	got := f.runContext(t.Context(), exit.OK, "", "--workspace", chatWorkspace, "flows", "list", chatChannelID)
	want := "cut-release\tCut a release\tversion 6\tMakes changes\n" +
		"> Tags the release branch.\n> Publishes the packages.\n" +
		"deploy-preview\tDeploy preview\tversion 14\tMakes changes\n" +
		"open-pulls-digest\tSummarize open pull requests\tversion 3\n"

	if got != want {
		t.Fatalf("flows list = %q, want %q", got, want)
	}

	var page struct {
		Items []struct {
			Slug        string         `json:"slug"`
			InputSchema map[string]any `json:"input_schema"`
		} `json:"items"`
	}

	got = f.selected(exit.OK, "", "flows", "list", chatChannelID)
	if err := sonic.ConfigStd.UnmarshalFromString(got, &page); err != nil || len(page.Items) != 3 ||
		page.Items[0].InputSchema["required"] == nil || page.Items[2].InputSchema != nil {
		t.Fatalf("--json lost the input schemas: %s", got)
	}

	f.api = func(*http.Request) *http.Response { return approvalsAuthReply(http.StatusOK, `{"items":[]}`) }
	if got := f.runContext(
		t.Context(), exit.OK, "", "--workspace", chatWorkspace, "flows", "list", chatChannelID,
	); !strings.HasPrefix(got, "No Flows commands here.") {
		t.Fatalf("an empty list did not say why: %q", got)
	}

	f.api = func(*http.Request) *http.Response {
		return approvalsAuthReply(http.StatusServiceUnavailable, `{"code":"flows_unavailable"}`)
	}
	if got := f.selected(exit.Failure, "", "flows", "list", chatChannelID); !strings.Contains(got,
		`"problem":"flows_unavailable"`) || !strings.Contains(got, "Chat can't list its commands") {
		t.Fatalf("an unavailable Flows was not reported: %s", got)
	}
}

func TestChatFlowsRunNeedsConfirmationForChanges(t *testing.T) {
	f := newChatFixture(t)
	f.login()

	launches := chatFlowsServer(t, f, chatFlowCommandsJSON, chatFlowCreated)
	inputs := `{"version":"0.9.0","registry_token":"` + chatSecretIn + `"}`
	file := filepath.Join(t.TempDir(), "inputs.json")

	if err := os.WriteFile(file, []byte(inputs), 0o600); err != nil {
		t.Fatal(err)
	}

	// Without a terminal, only --yes confirms; stdin holding the inputs is
	// no terminal either.
	got := f.runContext(t.Context(), exit.Blocked, "", chatFlowArgs("cut-release", "--input-json", file)...)
	f.runContext(t.Context(), exit.Blocked, inputs, chatFlowArgs("cut-release", "--input-json", "-")...)

	f.env.Terminal = func(any) bool { return true }
	f.runContext(t.Context(), exit.Blocked, inputs, chatFlowArgs("cut-release", "--input-json", "-")...)

	review := f.runContext(t.Context(), exit.OK, "no\n", chatFlowArgs("cut-release", "--input-json", file)...)
	if len(*launches) != 0 || !strings.Contains(got, "needs your confirmation") {
		t.Fatalf("a command that makes changes ran unconfirmed: %s", got)
	}

	for _, line := range []string{
		"Run Cut a release?\nCut a release makes changes outside Chat. Check what will run.",
		"  Version: Version 6, the active version.", "  Results: Posted in this thread: " + chatThreadID,
		"  Version: 0.9.0\n  Release branch: main\n  Registry token: Provided, not shown\n  Dry run: No\n",
		"Run cut-release? [y/N] ", "cancelled; nothing was started",
	} {
		if !strings.Contains(review, line) {
			t.Fatalf("the review lacks %q: %s", line, review)
		}
	}

	got = f.runContext(t.Context(), exit.OK, "y\n", chatFlowArgs("cut-release", "--input-json", file)...)
	want := "Ran /flow cut-release (version 6): run " + chatFlowRunID + ", queued (request "

	if !strings.Contains(got, want) || len(*launches) != 1 {
		t.Fatalf("a confirmed run did not print its receipt: %s", got)
	}

	f.env.Terminal = nil
	got = f.run(exit.OK, inputs, chatFlowArgs("cut-release", "--input-json", "-", "--yes")...)

	if !strings.Contains(got, `"run_id":"`+chatFlowRunID+`"`) || !strings.Contains(got, `"status":"queued"`) {
		t.Fatalf("--json lost the receipt: %s", got)
	}

	for _, launch := range *launches {
		if launch.Action != "flow_command" || !launch.ConfirmSideEffects || launch.Input["registry_token"] !=
			chatSecretIn || launch.Input["branch"] != "main" || launch.Input["dry_run"] != false {
			t.Fatalf("the launch lost its intent: %+v", launch)
		}
	}

	if (*launches)[0].RequestID == (*launches)[1].RequestID {
		t.Fatal("two runs shared a request ID")
	}

	if strings.Contains(review+got, chatSecretIn) {
		t.Fatal("a secret input was shown")
	}
}

func TestChatFlowsRunReadsSecretsOnlyFromStdinOrFile(t *testing.T) {
	f := newChatFixture(t)
	f.login()

	launches := chatFlowsServer(t, f, chatFlowCommandsJSON, chatFlowCreated)

	got := f.run(exit.Usage, "", chatFlowArgs("cut-release", "--yes", "--input", "version=0.9.0",
		"--input", "registry_token="+chatSecretIn)...)
	if len(*launches) != 0 || strings.Contains(got, chatSecretIn) || !strings.Contains(got, "is secret") {
		t.Fatalf("a secret input was accepted from argv or echoed: %s", got)
	}

	// --input sets the inputs it may, over the file's.
	got = f.run(exit.OK, `{"version":"1.0.0","registry_token":"`+chatSecretIn+`","dry_run":false}`,
		chatFlowArgs("cut-release", "--yes", "--input-json", "-", "--input", "version=0.9.1",
			"--input", "dry_run=true")...)

	if len(*launches) != 1 || (*launches)[0].Input["version"] != "0.9.1" || (*launches)[0].Input["dry_run"] != true ||
		(*launches)[0].Input["registry_token"] != chatSecretIn || strings.Contains(got, chatSecretIn) {
		t.Fatalf("the inputs were not merged as given: %+v %s", *launches, got)
	}
}

func TestChatFlowsRunChecksInputsBeforeSending(t *testing.T) {
	f := newChatFixture(t)
	f.login()

	launches := chatFlowsServer(t, f, chatFlowCommandsJSON, chatFlowCreated)

	got := f.run(exit.Usage, "", chatFlowArgs("deploy-preview", "--yes", "--input", "ttl_hours=99",
		"--input", "region=mars")...)
	for _, want := range []string{
		`{"path":"/ref","message":"Enter a branch or commit."}`,
		`{"path":"/region","message":"Choose one of: eu-west, us-east."}`,
		`{"path":"/ttl_hours","message":"Enter a number from 1 to 72."}`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("the refused inputs lack %s: %s", want, got)
		}
	}

	f.run(exit.Usage, "", chatFlowArgs("deploy-preview", "--yes", "--input", "ttl_hours=two")...)
	f.run(exit.Usage, "", chatFlowArgs("deploy-preview", "--yes", "--input", "colour=red")...)
	f.run(exit.Usage, "", chatFlowArgs("open-pulls-digest", "--input", "ref=main")...)
	f.run(exit.NotFound, "", chatFlowArgs("no-such-flow", "--yes")...)
	f.run(exit.Usage, "", chatFlowArgs("Not_A_Slug")...)

	if len(*launches) != 0 {
		t.Fatalf("invalid inputs reached Chat: %+v", *launches)
	}

	f.run(exit.OK, "", chatFlowArgs("deploy-preview", "--yes", "--input", "ref=main", "--input", "region=eu-west")...)

	if input := (*launches)[0].Input; input["ttl_hours"] != float64(24) || input["seed_data"] != false {
		t.Fatalf("unset inputs did not take their defaults: %+v", input)
	}

	// A command without changes runs without asking and confirms nothing.
	f.runContext(t.Context(), exit.OK, "", chatFlowArgs("open-pulls-digest")...)

	if launch := (*launches)[1]; launch.ConfirmSideEffects || launch.Input != nil {
		t.Fatalf("a command without changes or inputs was sent with them: %+v", launch)
	}
}

func TestChatFlowsRunRetriesWithTheSameRequestID(t *testing.T) {
	f := newChatFixture(t)
	f.login()

	launches := chatFlowsServer(t, f, chatFlowCommandsJSON, func(attempt int) *http.Response {
		switch attempt {
		case 1:
			return approvalsAuthReply(http.StatusServiceUnavailable, `{"code":"flows_unavailable"}`)
		case 2:
			return approvalsAuthReply(http.StatusCreated, `{"run_id":`)
		default:
			return approvalsAuthReply(http.StatusOK, `{"run_id":"`+chatFlowRunID+`","status":"running"}`)
		}
	})

	got := f.runContext(t.Context(), exit.OK, "", chatFlowArgs("open-pulls-digest")...)

	if len(*launches) != 3 || (*launches)[0].RequestID != (*launches)[2].RequestID ||
		(*launches)[1].RequestID != (*launches)[2].RequestID ||
		!strings.Contains(got, "run "+chatFlowRunID+", running (request "+(*launches)[0].RequestID+")") {
		t.Fatalf("the retries did not keep one request ID: %+v %s", *launches, got)
	}

	*launches = nil
	f.api = func(r *http.Request) *http.Response {
		if r.Method == http.MethodPost {
			*launches = append(*launches, chatFlowLaunch{})
			return approvalsAuthReply(http.StatusServiceUnavailable, `{"code":"flows_unavailable"}`)
		}

		return approvalsAuthReply(http.StatusOK, chatFlowCommandsJSON)
	}

	got = f.run(exit.Failure, "", chatFlowArgs("open-pulls-digest", "--request-id", chatRequestID)...)
	if len(*launches) != 3 || !strings.Contains(got, `"problem":"flows_unavailable"`) ||
		!strings.Contains(got, "won't start a second run (retry the same run with the same inputs and "+
			"--request-id "+chatRequestID+")") {
		t.Fatalf("an uncertain launch did not say how to retry it: %s", got)
	}
}

func TestChatFlowsRunKeepsTheRequestIDWhenARunMayExist(t *testing.T) {
	f := newChatFixture(t)
	f.login()

	launches := chatFlowsServer(t, f, chatFlowCommandsJSON, func(attempt int) *http.Response {
		if attempt == 1 {
			return approvalsAuthReply(http.StatusServiceUnavailable, `{"code":"flows_unavailable"}`)
		}

		return approvalsAuthReply(http.StatusConflict, `{"code":"flow_not_eligible"}`)
	})

	// An uncertain answer, then a refusal: the first attempt may have started it.
	got := f.run(exit.NotFound, "", chatFlowArgs("open-pulls-digest")...)
	if len(*launches) != 2 || strings.Contains(got, "Nothing was started") ||
		!strings.Contains(got, "--request-id "+(*launches)[0].RequestID+")") {
		t.Fatalf("a refusal after an uncertain answer lost the request ID: %s", got)
	}

	// A given request ID may already have a run, refused now (the third
	// launch: flow_not_eligible) or before sending.
	got = f.run(exit.NotFound, "", chatFlowArgs("open-pulls-digest", "--request-id", chatRequestID)...)
	got += f.run(exit.Usage, "", chatFlowArgs("deploy-preview", "--yes", "--request-id", chatRequestID)...)

	if len(*launches) != 3 || strings.Contains(got, "othing was started") ||
		strings.Count(got, "--request-id "+chatRequestID+")") != 2 {
		t.Fatalf("a refusal of a given request ID claimed nothing started: %s", got)
	}
}

// Secrets nested in an input, behind a $ref, or where no input leads.
const chatFlowSecretsJSON = `{"items":[{"command":"/flow rotate-keys","slug":"rotate-keys","name":"Rotate keys",` +
	`"description":"","workflow_id":"70000000-0000-4000-8000-000000000004",` +
	`"version_id":"80000000-0000-4000-8000-000000000004","version_number":2,"side_effects":true,` +
	`"input_schema":{"type":"object","required":["name"],"$defs":{"key":{"type":"string","format":"password"}},` +
	`"properties":{"name":{"type":"string","title":"Name","pattern":"^[a-z]+$","minLength":3,"maxLength":5},` +
	`"creds":{"type":"object","title":"Credentials","properties":{"token":{"type":"string","writeOnly":true}}},` +
	`"key":{"title":"Key","$ref":"#/$defs/key"},` +
	`"keys":{"type":"array","title":"Keys","items":{"anyOf":[{"$ref":"#/$defs/key"}]}}}}},` +
	`{"command":"/flow unplaced","slug":"unplaced","name":"Unplaced","description":"",` +
	`"workflow_id":"70000000-0000-4000-8000-000000000005","version_id":"80000000-0000-4000-8000-000000000005",` +
	`"version_number":1,"side_effects":false,"input_schema":{"type":"object",` +
	`"properties":{"name":{"type":"string"}},"allOf":[{"properties":{"pin":{"writeOnly":true}}}]}},` +
	`{"command":"/flow root-ref","slug":"root-ref","name":"Root ref","description":"",` +
	`"workflow_id":"70000000-0000-4000-8000-000000000006","version_id":"80000000-0000-4000-8000-000000000006",` +
	`"version_number":1,"side_effects":false,"input_schema":{"$ref":"#/$defs/base",` +
	`"$defs":{"base":{"properties":{"pin":{"writeOnly":true}}}},"properties":{"pin":{"type":"string"}}}},` +
	`{"command":"/flow unused-def","slug":"unused-def","name":"Unused definition","description":"",` +
	`"workflow_id":"70000000-0000-4000-8000-000000000007","version_id":"80000000-0000-4000-8000-000000000007",` +
	`"version_number":1,"side_effects":false,"input_schema":{"$defs":{"unused":{"writeOnly":true}},` +
	`"properties":{"name":{"type":"string"}}}}]}`

func TestChatFlowsRunFindsEverySecretInput(t *testing.T) {
	f := newChatFixture(t)
	f.login()

	launches := chatFlowsServer(t, f, chatFlowSecretsJSON, chatFlowCreated)

	for _, input := range []string{
		"creds={\"token\":\"" + chatSecretIn + "\"}", "key=" + chatSecretIn, "keys=[\"" + chatSecretIn + "\"]",
	} {
		got := f.run(exit.Usage, "", chatFlowArgs("rotate-keys", "--yes", "--input", "name=abc", "--input", input)...)
		if !strings.Contains(got, "is secret") || strings.Contains(got, chatSecretIn) {
			t.Fatalf("a nested or referenced secret was taken from argv: %s", got)
		}
	}

	for _, args := range [][]string{
		{"unplaced", "--input", "name=" + chatSecretIn},
		{"root-ref", "--input", "pin=" + chatSecretIn},
		{"unused-def", "--input", "name=" + chatSecretIn},
	} {
		if got := f.run(exit.Usage, "", chatFlowArgs(args[0], args[1:]...)...); !strings.Contains(got, "is secret") ||
			strings.Contains(got, chatSecretIn) {
			t.Fatalf("%s: a secret no input provably leads to did not make every input secret: %s", args[0], got)
		}
	}

	f.env.Terminal = func(any) bool { return true }
	inputs := `{"name":"abc","creds":{"token":"` + chatSecretIn + `"},"key":"` + chatSecretIn + `","keys":["` +
		chatSecretIn + `"]}`
	file := filepath.Join(t.TempDir(), "inputs.json")

	if err := os.WriteFile(file, []byte(inputs), 0o600); err != nil {
		t.Fatal(err)
	}

	review := f.runContext(t.Context(), exit.OK, "n\n", chatFlowArgs("rotate-keys", "--input-json", file)...)
	if !strings.Contains(review, "  Name: abc\n  Credentials: Provided, not shown\n  Key: Provided, not shown\n"+
		"  Keys: Provided, not shown\n") || strings.Contains(review, chatSecretIn) || len(*launches) != 0 {
		t.Fatalf("the review showed a secret input: %s", review)
	}
}

func TestChatFlowsRunChecksLengthsWithThePattern(t *testing.T) {
	f := newChatFixture(t)
	f.login()

	launches := chatFlowsServer(t, f, chatFlowSecretsJSON, chatFlowCreated)

	for name, want := range map[string]string{
		"abcdefg": "Use at most 5 characters.", "ab": "Use at least 3 characters.", "ab1": "This doesn't match the format",
	} {
		if got := f.run(exit.Usage, "", chatFlowArgs("rotate-keys", "--yes", "--input", "name="+name)...); !strings.
			Contains(got, `{"path":"/name","message":"`+want) {
			t.Fatalf("name %q was not refused with %q: %s", name, want, got)
		}
	}

	f.run(exit.OK, "", chatFlowArgs("rotate-keys", "--yes", "--input", "name=abcd")...)

	if len(*launches) != 1 {
		t.Fatalf("launches = %d, want only the valid one", len(*launches))
	}
}

func TestChatFlowsRunExplainsRefusals(t *testing.T) {
	for _, tc := range []struct {
		status              int
		code, body, message string
		want                exit.Code
	}{
		{
			http.StatusConflict, "flow_not_eligible", ``, "Summarize open pull requests can't run from Chat now",
			exit.NotFound,
		},
		{http.StatusConflict, "flow_confirmation_required", ``, "now makes changes outside Chat", exit.Blocked},
		{http.StatusForbidden, "flow_access_denied", ``, "needs run access in Flows and access to " +
			"example/private. Nothing was started.", exit.Auth},
		{http.StatusConflict, "channel_archived", ``, "the repository is archived", exit.Conflict},
		{
			http.StatusUnprocessableEntity, "flow_input_invalid", `,"title":"chat-secret-title","fields":[` +
				`{"path":"/ref","message":"Flows found no branch\u001b[31m"}]`,
			`"fields":[{"path":"/ref","message":"Flows found no branch\\x1b[31m"}]`, exit.Usage,
		},
	} {
		t.Run(tc.code, func(t *testing.T) {
			f := newChatFixture(t)
			f.login()

			launches := chatFlowsServer(t, f, chatFlowCommandsJSON, func(int) *http.Response {
				return approvalsAuthReply(tc.status, `{"code":"`+tc.code+`"`+tc.body+`}`)
			})

			got := f.run(tc.want, "", chatFlowArgs("open-pulls-digest")...)
			if !strings.Contains(got, tc.message) || !strings.Contains(got, `"problem":"`+tc.code+`"`) ||
				len(*launches) != 1 {
				t.Fatalf("refusal was not explained once: %s", got)
			}
		})
	}
}
