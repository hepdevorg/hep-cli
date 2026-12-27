package capture_test

import (
	"io"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/capture"
)

func write(t *testing.T, w http.ResponseWriter, media, body string) {
	t.Helper()
	w.Header().Set("Content-Type", media)

	if _, err := io.WriteString(w, body); err != nil {
		t.Error(err)
	}
}

// TestChromeSaysWhatIsWhere catches a note that reaches the agent naming the
// wrong part: the icon inside a button, something a dialog covers, or a
// field by what the person typed in it.
func TestChromeSaysWhatIsWhere(t *testing.T) {
	t.Parallel()

	chrome := launch(t)
	target := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		write(t, w, "text/html; charset=utf-8", `<!doctype html><style>
			body { margin: 0; font: 16px/20px sans-serif; } * { box-sizing: border-box; }
			body > * { position: absolute; margin: 0; }
		</style>
		<button class="hep-button primary wide" style="left:10px;top:10px;width:200px;height:40px">
			<svg width="20" height="20"><rect width="20" height="20"/></svg> <b>Track your</b>
			order</button>
		<label style="left:10px;top:60px;width:300px;height:40px">Email
			<input id="email" value="secret@example.test" placeholder="you@…"></label>
		<div style="left:10px;top:120px;width:100px;height:40px" class="covered">Covered</div>
		<section style="left:0;top:110px;width:390px;height:100px;background:white" data-testid="cart">
			<h2 style="position:absolute;left:10px;top:60px;margin:0">Your cart</h2></section>
		<x-total style="left:10px;top:300px;width:100px;height:40px"></x-total>
		<script>
			document.querySelector("x-total").attachShadow({mode: "open"}).innerHTML =
				'<a href="/pay" aria-label="Pay now" style="display:block;height:40px">€</a>'
		</script>`)
	})

	shot, err := chrome.Shoot(t.Context(), target, capture.Viewports[1], "light")
	if err != nil {
		t.Fatal(err)
	}

	var got struct {
		V     int
		Parts [][]any
	}

	if err = sonic.Unmarshal(shot.Parts, &got); err != nil || got.V != 1 {
		t.Fatalf("%s: %v", shot.Parts, err)
	}

	for _, want := range [][]any{
		{10., 10., 200., 40., "button", "Track your order", "button.hep-button.primary"},
		{0., 110., 390., 100., "area", "Your cart", `section[data-testid="cart"]`},
		{10., 300., 100., 40., "link", "Pay now", "a"},
	} {
		if !slices.ContainsFunc(got.Parts, func(part []any) bool { return slices.Equal(part, want) }) {
			t.Errorf("no part %v in %s", want, shot.Parts)
		}
	}

	for _, part := range got.Parts {
		if part[4] == "field" && (part[5] != "Email" || part[6] != "input#email") {
			t.Errorf("the field is %v; want its label and id, never its value", part)
		}

		if part[5] == "Covered" || part[4] == "icon" {
			t.Errorf("a covered part, or a button's own icon: %v", part)
		}
	}
}

// TestMockupHelper catches a mockup a person can't point at inside the
// review's sandbox, a click that both points and presses, and a helper that
// speaks (or takes clicks) before the review asks. Also a reply shown where
// its button was instead of where it is.
func TestMockupHelper(t *testing.T) {
	t.Parallel()

	chrome := launch(t)
	reports := make(chan url.Values, 1)

	target := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hep-point.js":
			w.Header().Set("Access-Control-Allow-Origin", "*")
			write(t, w, "text/javascript", string(capture.MockupHelper))
		case "/mockup":
			write(t, w, "text/html; charset=utf-8", `<!doctype html><script src="hep-point.js"></script>
				<style>body { margin: 0; height: 3000px; } button { position: absolute; left: 10px; top: 520px;
				width: 100px; height: 40px; }</style><button id="save">Save</button><script>
				let pressed = 0;
				const save = document.querySelector("button");
				save.onclick = () => { pressed++; };
				const press = (shiftKey) => {
					const box = save.getBoundingClientRect();
					save.dispatchEvent(new MouseEvent("click", {bubbles: true, cancelable: true, composed: true,
						detail: 1, shiftKey, clientX: box.left + 30, clientY: box.top + 10}));
				};
				addEventListener("message", ({data}) => {
					if (data === "press") press(false);
					if (data === "shift press") press(true);
					if (data === "scroll") scrollTo(0, 500);
					if (data === "count") parent.postMessage({pressed}, "*");
				});</script>`)
		case "/report":
			reports <- r.URL.Query()
		case "/":
			write(t, w, "text/html; charset=utf-8", `<!doctype html><iframe sandbox="allow-scripts" src="/mockup"
				style="width:300px;height:400px;border:0"></iframe><script>
				const said = [];
				const frame = document.querySelector("iframe").contentWindow;
				let heard = () => {};
				addEventListener("message", ({data}) => { said.push(data); heard(); });
				const until = (found) => new Promise((resolve) => {
					heard = () => { const it = said.find(found); if (it) resolve(it); };
					heard();
				});
				(async () => {
					await until((it) => it.ready);
					await new Promise((done) => setTimeout(done, 50));
					frame.postMessage("press", "*");
					frame.postMessage("scroll", "*");
					frame.postMessage("count", "*");
					await until((it) => it.pressed === 1);
					const quiet = !said.some((it) => it.pointed);
					// Trying it, only a press with Shift points, and only once asked.
					frame.postMessage("shift press", "*");
					frame.postMessage({hep: "point", v: 1, on: false, shift: true, pins: []}, "*");
					frame.postMessage("press", "*");
					frame.postMessage("shift press", "*");
					await until((it) => it.pointed);
					frame.postMessage("count", "*");
					const {pressed: tried} = await until((it) => it.pressed > 1);
					const once = said.filter((it) => it.pointed).length === 1;
					said.length = 0;
					frame.postMessage({hep: "point", v: 1, on: true, pins: []}, "*");
					frame.postMessage("press", "*");
					const {pointed} = await until((it) => it.pointed);
					frame.postMessage({hep: "point", v: 1, on: true, show: "b", pins: [
						{key: "a", number: 1, x: 5, y: 5, sent: true},
						{key: "b", number: 2, x: 5, y: 2500, sent: true, reply: "done",
							part: {role: "button", name: "Keep", mark: "button#save"}},
					]}, "*");
					const shown = await until((it) => it.pin);
					said.length = 0;
					frame.postMessage("count", "*");
					const {pressed} = await until((it) => "pressed" in it);
					await fetch("/report?" + new URLSearchParams({quiet, tried, once, pressed, shown: JSON.stringify(shown), pointed: JSON.stringify(pointed)}));
				})();</script>`)
		default:
			http.NotFound(w, r)
		}
	})

	if _, err := chrome.Shoot(t.Context(), target, capture.Viewports[0], "light"); err != nil {
		t.Fatal(err)
	}

	select {
	case got := <-reports:
		var pointed struct {
			X, Y, Width int
			Left, Top   float64
			Part        struct {
				X, Y, Width, Height int
				Role, Name, Mark    string
			}
		}

		if err := sonic.UnmarshalString(got.Get("pointed"), &pointed); err != nil {
			t.Fatal(err)
		}

		// The mockup is scrolled 500 down: the place on the page, and on
		// what is shown of it.
		if pointed.X != 40 || pointed.Y != 530 || pointed.Width != 300 || pointed.Left != 40 || pointed.Top != 30 ||
			pointed.Part.X != 10 || pointed.Part.Y != 520 || pointed.Part.Width != 100 || pointed.Part.Height != 40 ||
			pointed.Part.Role != "button" || pointed.Part.Name != "Save" || pointed.Part.Mark != "button#save" {
			t.Errorf("pointed at %s", got.Get("pointed"))
		}

		// The note was left on "Keep", since renamed and moved: its pin is on
		// the button now, scrolled into view.
		var shown struct {
			Pin       string
			Left, Top float64
		}

		if err := sonic.UnmarshalString(got.Get("shown"), &shown); err != nil || shown.Pin != "b" || shown.Left != 98 ||
			shown.Top < 100 || shown.Top > 300 {
			t.Errorf("the replied note shows at %s, %v", got.Get("shown"), err)
		}

		if got.Get("quiet") != "true" || got.Get("tried") != "3" || got.Get("once") != "true" ||
			got.Get("pressed") != "3" {
			t.Errorf("before being asked quiet=%s; presses the mockup got: %s tried, %s in all, want 3 and 3; "+
				"only the asked-for Shift press pointed: %s", got.Get("quiet"), got.Get("tried"), got.Get("pressed"),
				got.Get("once"))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the mockup never said what was pointed at")
	}
}
