package ada

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/miantiao-me/ada/src/wire"
)

func TestAutomaticTitleRunsOutsideTheTurn(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	for _, tc := range []struct {
		name   string
		cancel bool
		rename bool
		fast   bool
	}{
		{name: "a completed turn can return before naming finishes", fast: true},
		{name: "cancelling a turn keeps its title request", cancel: true},
		{name: "a later title takes precedence", rename: true, fast: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requested := make(chan wire.Object, 1)
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request wire.Object
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					http.Error(w, "invalid request", http.StatusBadRequest)
					return
				}
				text := "Finished."
				if request["model"] == "short-title" {
					requested <- request
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
					text = "<think>Discard this reasoning</think>\n\n**TITLE:** « Fix\t    unicode title!? »\nExtra line"
				} else if tc.cancel {
					<-r.Context().Done()
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(wire.Object{"id": "msg_fixture", "stop_reason": "end_turn",
					"usage":   wire.Object{"input_tokens": 13, "output_tokens": 4},
					"content": []wire.Block{{Type: "text", Text: text}}})
			}))
			defer server.Close()
			cwd := t.TempDir()
			var titleModel ModelSpec
			titleModel.Fast.Tier = "fast"
			cfg := Config{Model: "fixture/chat", Titles: "fixture/short-title", MaxSteps: 3, Fast: new(!tc.fast),
				Providers: map[string]Provider{"fixture": {
					API: "anthropic-messages", BaseURL: server.URL, Models: map[string]ModelSpec{"short-title": titleModel},
				}}}
			k, err := openKernel(cwd, ":memory:", cfg, &LLM{client: server.Client()}, OpenOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer k.Close()
			k.SetReportModel(cfg.Model, cfg.Effort, tc.fast)
			session, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			updates := make(chan Update, 3)
			text := "Fix scripts " + strings.Repeat("界", 750)
			result, err := k.Start(context.Background(), session.ID, Prompt{Text: text, Fast: new(!tc.fast), Emit: func(u Update) {
				if u.Kind == "title" || u.Kind == "turn_start" {
					updates <- u
				}
			}})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case request := <-requested:
				if (request["speed"] == "fast") != tc.fast {
					t.Errorf("title speed = %v, want default fast mode %t", request["speed"], tc.fast)
				}
				messages := wire.Arr(request["messages"])
				content := wire.Arr(wire.Obj(messages[0])["content"])
				message := wire.Str(wire.Obj(content[0])["text"])
				inside := strings.SplitN(strings.SplitN(message, "<message>\n", 2)[1], "\n</message>", 2)[0]
				if len(inside) != 1998 || !utf8.ValidString(inside) || !strings.HasPrefix(text, inside) || len(wire.Arr(request["tools"])) != 0 {
					t.Fatalf("unexpected title input length %d or attached tools", len(inside))
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no title request")
			}
			wantStop := "end_turn"
			if tc.cancel {
				k.Cancel(session.ID)
				wantStop = "cancelled"
			}
			select {
			case r := <-result:
				if r.Stop != wantStop {
					t.Fatalf("got stop %q (%s), want %q", r.Stop, r.Error, wantStop)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("turn waited for its title")
			}
			placeholder := "Fix scripts " + strings.Repeat("界", 22)
			select {
			case got := <-updates:
				if got.Kind != "title" || got.Text != placeholder {
					t.Fatalf("first update: kind %q, text %q, want title %q", got.Kind, got.Text, placeholder)
				}
			default:
				t.Fatal("no placeholder title was published")
			}
			select {
			case got := <-updates:
				if got.Kind != "turn_start" {
					t.Fatalf("second update was %q, want turn_start", got.Kind)
				}
			default:
				t.Fatal("no turn start was published")
			}
			wantTitle := "Fix unicode title"
			if tc.rename {
				wantTitle = "My title"
				if err := k.Store.Title(session.ID, wantTitle); err != nil {
					t.Fatal(err)
				}
			}
			close(release)
			k.titleJobs.Wait()
			stored, err := k.Store.Session(session.ID)
			if err != nil || stored.Title != wantTitle {
				t.Fatalf("stored title %q, want %q (err %v)", stored.Title, wantTitle, err)
			}
			events, err := k.Store.Events(session.ID, true)
			if err != nil || len(events) == 0 {
				t.Fatalf("title history: %v, %v", events, err)
			}
			last := events[len(events)-1]
			payload := wire.ParseExact(last.Payload)
			if last.Kind != "model_usage" || payload["role"] != "title" || payload["model"] != "short-title" ||
				wire.Str(payload["message_id"]) == "" || last.TokensIn != 13 || last.TokensOut != 4 || payload["content"] != nil {
				t.Fatalf("title usage: %s: %s", last.Kind, last.Payload)
			}
			if tc.rename {
				if len(updates) != 0 {
					t.Fatal("generated title was announced after the rename")
				}
			} else if len(updates) != 1 || (<-updates).Text != wantTitle {
				t.Fatalf("generated title update %q was not published", wantTitle)
			}
		})
	}
}
