package cli_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	subscriptionID   = "90000000-0000-4000-8000-000000000001"
	subscriptionPath = "/v1/devices/current/subscriptions"
)

func subscriptionJSON(device, target, extra string) string {
	return `{"id":"` + subscriptionID + `","device":{"id":"` + device + `","name":"Writing laptop","active":true},` +
		`"target":"` + target + `",` + extra + `"origin":"device","created_at":"` + agentDMTimestamp + `"}`
}

func TestChatDeviceSubscriptionsAddOnlyForThisSeatAndCheckTheReceipt(t *testing.T) {
	var bodies []string

	reply := subscriptionJSON(chooserSeat, "channel",
		`"channel_id":"`+workChannel+`","event_types":["checks_failing","run_failed"],`)
	f := newSeatFixture(t, func(r *http.Request, body []byte) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.Path != subscriptionPath {
			t.Fatalf("unexpected subscription request: %s %s", r.Method, r.URL)
		}

		bodies = append(bodies, string(body))

		return approvalsAuthReply(http.StatusOK, reply), nil
	})
	add := func(opts ...string) []string { return seatArgs([]string{"subscriptions", "add"}, opts...) }

	out := f.run(exit.OK, "", add("--channel-id", workChannel, "--event-type", "checks_failing",
		"--event-type", "run_failed")...)
	if !strings.Contains(out, subscriptionID) || len(bodies) != 1 || bodies[0] !=
		`{"target":"channel","channel_id":"`+workChannel+`","event_types":["checks_failing","run_failed"]}` {
		t.Fatalf("unexpected channel subscription: %s %q", out, bodies)
	}

	reply = subscriptionJSON(chooserSeat, "thread", `"channel_id":"`+workChannel+`","root_id":"`+workRoot+`",`)

	f.run(exit.OK, "", add("--channel-id", workChannel, "--root-id", workRoot)...)

	if bodies[1] != `{"target":"thread","channel_id":"`+workChannel+`","root_id":"`+workRoot+`"}` {
		t.Fatalf("unexpected thread subscription: %q", bodies[1])
	}

	// Threads take no filter; a filter names known-shaped event types; only
	// this seat subscribes itself.
	for _, bad := range [][]string{
		add("--channel-id", workChannel, "--root-id", workRoot, "--event-type", "checks_failing"),
		add("--channel-id", workChannel, "--event-type", "Checks Failing"),
		add("--channel-id", workChannel, "--event-type", ""),
		add("--root-id", workRoot),
	} {
		f.run(exit.Usage, "", bad...)
	}

	// Another seat's enrollment is refused locally, before Chat is asked.
	f.run(exit.Auth, "", add("--channel-id", workChannel, "--device-id", siblingSeat)...)

	if len(bodies) != 2 {
		t.Fatalf("invalid subscriptions reached Chat: %q", bodies)
	}

	for _, receipt := range []string{
		subscriptionJSON(siblingSeat, "thread", `"channel_id":"`+workChannel+`","root_id":"`+workRoot+`",`),
		subscriptionJSON(chooserSeat, "channel", `"channel_id":"`+workChannel+`",`),
		subscriptionJSON(chooserSeat, "thread", `"channel_id":"`+workChannel+`","root_id":"`+workAttempt+`",`),
		strings.Replace(subscriptionJSON(chooserSeat, "thread",
			`"channel_id":"`+workChannel+`","root_id":"`+workRoot+`",`), `"device"`, `"browser"`, 1),
	} {
		reply = receipt

		f.run(exit.Failure, "", add("--channel-id", workChannel, "--root-id", workRoot)...)
	}
}

func TestChatDeviceSubscriptionsListRemoveAndEventTypes(t *testing.T) {
	item := subscriptionJSON(chooserSeat, "workspace", "")
	deleted := 0

	f := newSeatFixture(t, func(r *http.Request, _ []byte) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == subscriptionPath && r.URL.Query().Get("limit") == "50":
			return approvalsAuthReply(http.StatusOK, `{"items":[`+item+`]}`), nil
		case r.Method == http.MethodDelete && r.URL.Path == subscriptionPath+"/"+subscriptionID:
			deleted++

			return approvalsAuthReply(http.StatusNoContent, ""), nil
		case r.Method == http.MethodDelete && r.URL.Path == subscriptionPath+"/"+workRoot:
			// Chat refuses a browser-created or another seat's subscription.
			return approvalsAuthReply(
				http.StatusNotFound,
				`{"code":"not_found","detail":"private upstream description"}`,
			), nil
		case r.Method == http.MethodGet && r.URL.Path == "/v1/agent-subscriptions/event-types":
			return approvalsAuthReply(http.StatusOK,
				`{"items":[{"event_type":"checks_failing","label":"Checks failing","channel_wide":true},`+
					`{"event_type":"thread_reply","label":"Reply in the thread","channel_wide":false}]}`), nil
		}

		t.Fatalf("unexpected request: %s %s", r.Method, r.URL)

		return nil, nil
	})

	out := f.run(exit.OK, "", seatArgs([]string{"subscriptions", "list"}, "--limit", "50")...)
	if !strings.Contains(out, `"origin":"device"`) || !strings.Contains(out, `"target":"workspace"`) {
		t.Fatalf("subscriptions were not listed: %s", out)
	}

	for _, bad := range []string{
		subscriptionJSON(siblingSeat, "workspace", ""),
		subscriptionJSON(chooserSeat, "workspace", `"channel_id":"`+workChannel+`",`),
		subscriptionJSON(chooserSeat, "thread", `"channel_id":"`+workChannel+`",`),
		subscriptionJSON(chooserSeat, "channel", `"channel_id":"`+workChannel+`","event_types":[],`),
		subscriptionJSON(chooserSeat, "galaxy", ""),
	} {
		item = bad

		f.run(exit.Failure, "", seatArgs([]string{"subscriptions", "list"}, "--limit", "50")...)
	}

	out = f.run(exit.OK, "", seatArgs([]string{"subscriptions", "remove"}, "--subscription-id", subscriptionID)...)

	var removed struct {
		Revoked        bool   `json:"revoked"`
		SubscriptionID string `json:"subscription_id"`
	}
	if err := sonic.ConfigStd.Unmarshal([]byte(out), &removed); err != nil || !removed.Revoked ||
		removed.SubscriptionID != subscriptionID || deleted != 1 {
		t.Fatalf("unexpected removal: %s (%v)", out, err)
	}

	f.run(exit.Usage, "", seatArgs([]string{"subscriptions", "remove"}, "--subscription-id", "not-a-uuid")...)

	out = f.run(exit.NotFound, "", seatArgs([]string{"subscriptions", "remove"}, "--subscription-id", workRoot)...)
	if !strings.Contains(out, "this device created") || strings.Contains(out, "private upstream description") {
		t.Fatalf("unexpected refusal: %s", out)
	}

	out = f.run(exit.OK, "", seatArgs([]string{"subscriptions", "event-types"})...)
	if !strings.Contains(out, `"event_type":"checks_failing"`) || !strings.Contains(out, `"channel_wide":false`) {
		t.Fatalf("event types were not listed: %s", out)
	}
}

func TestChatDeviceSubscriptionProblemsAreAllowlisted(t *testing.T) {
	for _, problem := range []string{"subscription_conflict", "subscription_limit"} {
		t.Run(problem, func(t *testing.T) {
			f := newSeatFixture(t, func(*http.Request, []byte) (*http.Response, error) {
				return approvalsAuthReply(http.StatusConflict,
					`{"code":"`+problem+`","detail":"private upstream description"}`), nil
			})
			out := f.run(exit.Conflict, "", seatArgs([]string{"subscriptions", "add"}, "--channel-id", workChannel)...)

			var failure struct {
				Error struct{ Problem, Message string }
			}
			if err := sonic.ConfigStd.Unmarshal([]byte(out), &failure); err != nil ||
				failure.Error.Problem != problem || !strings.Contains(failure.Error.Message, "remove") ||
				strings.Contains(out, "private upstream description") {
				t.Fatalf("unexpected failure: %s (%v)", out, err)
			}
		})
	}
}

func TestChatDeviceFeedCarriesSubscriptionEventsAsData(t *testing.T) {
	const event = `{"sequence":4,"kind":"subscription_event","created_at":"` + agentDMTimestamp + `","source":{` +
		`"actor":"integration","channel_id":"` + workChannel + `","root_id":"` + workRoot + `",` +
		`"reply_id":"` + workReply + `","event_type":"checks_failing","pull_number":7},` +
		`"untrusted":{"text":"Checks failing (2)"}}`

	body := event

	f := newFeedFixture(t, func(*http.Request) (*http.Response, error) {
		return approvalsAuthReply(http.StatusOK, `{"items":[`+body+`],"cursor":"c","more":false}`), nil
	})

	out := f.run(exit.OK, "", feedArgs(ompJoinOwner, "read")...)

	var page struct {
		Items []struct {
			Text      *string
			Untrusted struct{ Text string }
			Source    map[string]any
		}
	}
	if err := sonic.ConfigStd.Unmarshal([]byte(out), &page); err != nil || len(page.Items) != 1 {
		t.Fatalf("unexpected page: %s (%v)", out, err)
	}

	item := page.Items[0]
	if item.Text != nil || item.Untrusted.Text != "Checks failing (2)" ||
		item.Source["event_type"] != "checks_failing" || item.Source["pull_number"] != float64(7) ||
		item.Source["actor"] != "integration" {
		t.Fatalf("subscription event lost its data: %s", out)
	}

	// An issue thread's event names its issue, not a pull request.
	body = strings.Replace(
		strings.Replace(event, `"pull_number":7`, `"issue_number":9`, 1),
		"checks_failing",
		"issue_closed",
		1,
	)
	out = f.run(exit.OK, "", feedArgs(ompJoinOwner, "read")...)

	var issuePage struct {
		Items []struct{ Source map[string]any }
	}
	if err := sonic.ConfigStd.Unmarshal([]byte(out), &issuePage); err != nil || len(issuePage.Items) != 1 ||
		issuePage.Items[0].Source["issue_number"] != float64(9) || issuePage.Items[0].Source["pull_number"] != nil ||
		issuePage.Items[0].Source["event_type"] != "issue_closed" {
		t.Fatalf("issue event lost its data: %s (%v)", out, err)
	}

	for _, invalid := range []string{
		strings.Replace(event, `"untrusted":{"text":"Checks failing (2)"}`, `"text":"Checks failing (2)"`, 1),
		strings.Replace(event, `,"event_type":"checks_failing"`, "", 1),
		strings.Replace(event, `"root_id":"`+workRoot+`",`, "", 1),
		strings.Replace(event, `"event_type":"checks_failing"`, `"event_type":"Checks failing"`, 1),
		strings.Replace(event, `"pull_number":7`, `"pull_number":-7`, 1),
		strings.Replace(event, `"pull_number":7`, `"issue_number":-9`, 1),
		strings.Replace(event, `"pull_number":7`, `"pull_number":7,"issue_number":9`, 1),
	} {
		body = invalid

		f.run(exit.Failure, "", feedArgs(ompJoinOwner, "read")...)
	}
}
