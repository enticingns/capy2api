// Command verify is an end-to-end smoke test for the reverse-engineered Capy
// protocol and the capy2api upstream client.
//
// It exercises only read paths (me / models / jams) so it costs no credits and
// starts no agent run:
//
//	client JWT  --(Clerk cookie + Origin)-->  session JWT with azp=capy://app
//	session JWT --(Bearer + x-capy-client-*)-->  GET /app/me
//	                                          -->  GET /app/models
//	                                          -->  GET /app/orgs/{org}/jams
//
// Usage:
//
//	capy2api-verify -auths ./auths
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"capy2api/internal/capyauth"
	"capy2api/internal/config"
	"capy2api/internal/store"
	"capy2api/internal/upstream"
)

func main() {
	authDir := flag.String("auths", "./auths", "auths dir")
	timeout := flag.Duration("timeout", 60*time.Second, "overall timeout")
	streamJam := flag.String("stream", "", "if set, stream this jam's events for -stream-for and print parsed text")
	streamFor := flag.Duration("stream-for", 10*time.Second, "how long to read the event stream")
	flag.Parse()

	cfg := config.Defaults()
	st, err := store.Open(*authDir)
	if err != nil {
		fail("open store: %v", err)
	}
	accts, err := st.List()
	if err != nil {
		fail("list accounts: %v", err)
	}
	if len(accts) == 0 {
		fail("no accounts in %s; run capy2api-import first", *authDir)
	}
	a := accts[0]
	fmt.Printf("account  uid=%s  session=%s  org=%s\n\n", a.UID, a.SessionID, a.DefaultOrg())

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	// 1. Token exchange.
	mgr := capyauth.NewManager(cfg)
	start := time.Now()
	jwt, err := mgr.SessionJWT(ctx, a.UID, a.SessionID, a.ClientJWT)
	if err != nil {
		fail("token exchange: %v", err)
	}
	fmt.Printf("[ok] token exchange  %d bytes in %s\n", len(jwt), time.Since(start).Round(time.Millisecond))
	if azp := claim(jwt, "azp"); azp != "capy://app" {
		fmt.Printf("     WARNING: azp=%q (expected capy://app); API calls will 401\n", azp)
	} else {
		fmt.Printf("     azp=%s (business API accepts this)\n", azp)
	}

	client := upstream.NewClient(cfg)

	// 2. Profile.
	me, err := client.GetMe(ctx, jwt)
	if err != nil {
		fail("GET /app/me: %v", err)
	}
	fmt.Printf("[ok] /app/me         %s <%s>\n", me.ID, me.Email)

	// 3. Model catalog.
	models, err := client.ListModels(ctx, jwt)
	if err != nil {
		fail("GET /app/models: %v", err)
	}
	fmt.Printf("[ok] /app/models     %d models\n", len(models))
	for i, m := range models {
		if i >= 5 {
			fmt.Printf("     ... and %d more\n", len(models)-5)
			break
		}
		fmt.Printf("     - %-42s %s\n", m.ID, m.Name)
	}

	// 4. Thread list.
	jams, err := client.ListJams(ctx, jwt, a.DefaultOrg(), 5)
	if err != nil {
		fail("GET /app/orgs/{org}/jams: %v", err)
	}
	fmt.Printf("[ok] /app/.../jams  %d threads\n", len(jams))
	for i, j := range jams {
		if i >= 5 {
			break
		}
		fmt.Printf("     - %s  [%s]  %s\n", j.ID, j.Status, truncate(j.Title, 40))
	}

	fmt.Println("\nall read paths OK")

	// 5. Optionally exercise the event stream against an existing jam. This is
	// read-only: it does not post a message, so no run is started.
	if *streamJam != "" {
		fmt.Printf("\n=== streaming %s for %s ===\n", *streamJam, *streamFor)
		sctx, scancel := context.WithTimeout(ctx, *streamFor)
		defer scancel()
		seen := 0
		err := client.Stream(sctx, jwt, a.DefaultOrg(), *streamJam, func(f upstream.Frame) error {
			seen++
			switch f.Kind {
			case upstream.FramePage:
				fmt.Printf("[page] serverNow=%s\n", f.ServerNow)
			case upstream.FrameEvent:
				var ev upstream.Event
				if err := json.Unmarshal(f.Item, &ev); err != nil {
					return nil
				}
				var p upstream.AssistantPayload
				_ = json.Unmarshal(ev.Payload, &p)
				switch ev.Kind {
				case "assistant":
					text, hasText := upstream.ExtractText(ev.Payload)
					think := upstream.ExtractThinking(ev.Payload)
					fmt.Printf("[assistant] actor=%s stop=%s textLen=%d thinkingLen=%d\n",
						p.Actor.Type, p.StopReason, len(text), len(think))
					if hasText {
						fmt.Printf("            TEXT: %s\n", oneLine(text, 200))
					}
				case "error":
					var ep upstream.ErrorPayload
					_ = json.Unmarshal(ev.Payload, &ep)
					fmt.Printf("[error] code=%s msg=%s\n", ep.Code, oneLine(ep.Message, 160))
				case "tool_result":
					fmt.Printf("[tool_result] %d blocks\n", len(p.Blocks))
				default:
					fmt.Printf("[%s] state=%s\n", ev.Kind, ev.State)
				}
			case upstream.FrameEnd:
				fmt.Printf("[end] cursor=%s\n", f.Cursor)
				return errStreamDone
			}
			return nil
		})
		if err != nil && !errors.Is(err, errStreamDone) && !errors.Is(err, context.DeadlineExceeded) {
			fmt.Printf("stream ended: %v\n", err)
		}
		fmt.Printf("frames read: %d\n", seen)
	}
}

// errStreamDone stops the stream loop when an "end" frame arrives.
var errStreamDone = errors.New("stream done")

// oneLine collapses whitespace so multi-line agent text stays readable.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "FAIL: "+format+"\n", args...)
	os.Exit(1)
}

// claim decodes a single claim from a JWT payload. Signature verification is
// unnecessary here: the token came straight from Clerk over TLS and we only
// use this for diagnostics.
func claim(tok, name string) string {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	if v, ok := m[name].(string); ok {
		return v
	}
	return ""
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}
