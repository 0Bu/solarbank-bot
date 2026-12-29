package solix

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// handlerRoundTripper routes http.Client requests directly to an http.Handler
// in-process so tests never depend on TCP socket permissions or ephemeral ports.
type handlerRoundTripper struct {
	handler http.Handler
}

func (rt handlerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	rt.handler.ServeHTTP(rec, req)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

func newTestHTTPClient(h http.Handler) *http.Client {
	return &http.Client{Transport: handlerRoundTripper{handler: h}}
}

func TestClientFullFlowAndAuthRetry(t *testing.T) {
	var loginCalls atomic.Int32
	var scenCalls atomic.Int32
	var setCalled atomic.Int32
	var lastSetParamData string

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.Header.Get("App-Name") != "anker_power" || r.Header.Get("Model-Type") != "DESKTOP" || r.Header.Get("Os-Type") != "android" {
			http.Error(w, "missing standard headers", http.StatusBadRequest)
			return
		}

		switch r.URL.Path {
		case PathLogin:
			n := loginCalls.Add(1)
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if body["ab"] != "DE" || body["email"] != "bot@example.com" || body["enc"] != float64(0) {
				http.Error(w, "unexpected login payload", http.StatusBadRequest)
				return
			}
			cs, _ := body["client_secret_info"].(map[string]any)
			if pub, _ := cs["public_key"].(string); len(pub) != 130 {
				http.Error(w, "invalid client public key", http.StatusBadRequest)
				return
			}
			token := "token-1"
			if n > 1 {
				token = "token-2"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{
					"user_id":          "user-42",
					"auth_token":       token,
					"token_expires_at": time.Now().Add(time.Hour).Unix(),
				},
			})

		case PathGetSiteList:
			if r.Header.Get("X-Auth-Token") != "token-1" || r.Header.Get("Gtoken") != ComputeGToken("user-42") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"site_list": []map[string]any{
						{"site_id": "site-heim-001", "site_name": "Heim", "power_site_type": 12},
					},
				},
			})

		case PathGetScenInfo:
			n := scenCalls.Add(1)
			// Simulate session kickout on first call -> client must re-login and retry seamlessly.
			if n == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 21105,
					"msg":  "session expired",
				})
				return
			}
			if r.Header.Get("X-Auth-Token") != "token-2" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"site_info": map[string]any{"site_id": "site-heim-001", "site_name": "Heim"},
					"solarbank_info": map[string]any{
						"solarbank_list": []map[string]any{
							{"device_pn": "A17C5", "device_sn": "SN1", "battery_power": "88"},
						},
						"total_photovoltaic_power": "500",
						"total_output_power":       "200",
					},
				},
			})

		case PathGetSiteDevParam:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch body["param_type"] {
			case "6":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"param_data": `{"mode_type":1,"manual_backup":{"ranges":[],"switch":false}}`,
					},
				})
			case "18":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"param_data": `{"discharge_lower_limit":10,"soc_max":100}`,
					},
				})
			default:
				http.Error(w, "unknown param_type", http.StatusBadRequest)
			}

		case PathSetSiteDevParam:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["param_type"] != "6" || body["cmd"] != float64(17) {
				http.Error(w, "unexpected set_site_device_param fields", http.StatusBadRequest)
				return
			}
			lastSetParamData, _ = body["param_data"].(string)
			setCalled.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success"})

		default:
			http.NotFound(w, r)
		}
	})

	var reqCount atomic.Int32
	client := NewClient(ClientOptions{
		Email:      "bot@example.com",
		Password:   "secret",
		Country:    "DE",
		BaseURL:    "https://mock.anker.local",
		HTTPClient: newTestHTTPClient(handler),
		OnRequest:  func(string) { reqCount.Add(1) },
	})

	ctx := context.Background()
	sites, err := client.GetSiteList(ctx)
	if err != nil {
		t.Fatalf("GetSiteList: %v", err)
	}
	if len(sites) != 1 || sites[0].SiteID != "site-heim-001" {
		t.Fatalf("unexpected sites: %+v", sites)
	}

	scen, err := client.GetScenInfo(ctx, "site-heim-001")
	if err != nil {
		t.Fatalf("GetScenInfo: %v", err)
	}
	if len(scen.SolarbankInfo.SolarbankList) != 1 || scen.SolarbankInfo.SolarbankList[0].DeviceSN != "SN1" {
		t.Fatalf("unexpected scen: %+v", scen)
	}
	if loginCalls.Load() != 2 {
		t.Errorf("expected 2 login calls (initial + kickout retry), got %d", loginCalls.Load())
	}

	sched, err := client.GetScheduleParam(ctx, "site-heim-001")
	if err != nil {
		t.Fatalf("GetScheduleParam: %v", err)
	}
	if sched.ModeType != UsageModeSmartMeter {
		t.Errorf("ModeType = %v, want smartmeter", sched.ModeType)
	}

	station, err := client.GetStationParam(ctx, "site-heim-001")
	if err != nil {
		t.Fatalf("GetStationParam: %v", err)
	}
	if socMin, ok := station.ResolvedSOCMin(); !ok || socMin != 10 {
		t.Errorf("ResolvedSOCMin = (%d, %v), want (10, true)", socMin, ok)
	}

	if err := client.SetScheduleParam(ctx, "site-heim-001", `{"mode_type":3}`); err != nil {
		t.Fatalf("SetScheduleParam: %v", err)
	}
	if setCalled.Load() != 1 || lastSetParamData != `{"mode_type":3}` {
		t.Errorf("unexpected set call count=%d data=%q", setCalled.Load(), lastSetParamData)
	}
	if reqCount.Load() != 8 {
		// login1 + site_list + scen(21105) + login2 + scen(ok) + param6 + param18 + set_param6 = 8
		t.Errorf("expected 8 outbound HTTP requests, got %d", reqCount.Load())
	}
}

func TestClientLoginRegionRedirect(t *testing.T) {
	var hosts []string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hosts = append(hosts, r.Host)
		w.Header().Set("Content-Type", "application/json")
		if r.Host == "ankerpower-api.anker.com" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"domain": "ankerpower-api-eu.anker.com",
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"user_id":    "u1",
				"auth_token": "tok-eu",
			},
		})
	})

	client := NewClient(ClientOptions{
		Email:      "bot@example.com",
		Password:   "pw",
		Country:    "US",
		HTTPClient: newTestHTTPClient(handler),
	})
	if err := client.Login(context.Background()); err != nil {
		t.Fatalf("Login with redirect: %v", err)
	}
	if len(hosts) != 2 || hosts[0] != "ankerpower-api.anker.com" || hosts[1] != "ankerpower-api-eu.anker.com" {
		t.Fatalf("unexpected redirect hosts: %v", hosts)
	}
}

func TestClientAuthFailureReturnsAuthError(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 26006,
			"msg":  "invalid credentials",
		})
	})

	client := NewClient(ClientOptions{
		Email:      "bot@example.com",
		Password:   "wrong",
		Country:    "DE",
		BaseURL:    "https://mock.anker.local",
		HTTPClient: newTestHTTPClient(handler),
	})

	err := client.Login(context.Background())
	var authErr *AuthError
	if !errors.As(err, &authErr) {
		t.Fatalf("expected *AuthError, got %T (%v)", err, err)
	}
	if authErr.APICode != 26006 {
		t.Errorf("APICode = %d, want 26006", authErr.APICode)
	}
}

func TestClientHTTP463InvokesEncryptionHook(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(463)
	})

	client := NewClient(ClientOptions{
		Email:      "bot@example.com",
		Password:   "pw",
		Country:    "DE",
		BaseURL:    "https://mock.anker.local",
		HTTPClient: newTestHTTPClient(handler),
	})

	err := client.Login(context.Background())
	if err == nil {
		t.Fatal("expected error on HTTP 463 with noop EncryptionHandler")
	}
	if !strings.Contains(err.Error(), "463") || !strings.Contains(err.Error(), "EncryptionHandler") {
		t.Errorf("expected HTTP 463 EncryptionHandler error, got: %v", err)
	}
}

func TestClientPinnedBaseURLNotOverwrittenByDomain(t *testing.T) {
	var seenHosts []string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHosts = append(seenHosts, r.Host)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case PathLogin:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"user_id":    "u1",
					"auth_token": "tok-1",
					"domain":     "ankerpower-api-eu.anker.com",
				},
			})
		case PathGetSiteList:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"site_list": []any{}},
			})
		}
	})

	client := NewClient(ClientOptions{
		Email:      "bot@example.com",
		Password:   "pw",
		Country:    "DE",
		BaseURL:    "https://mock.anker.local",
		HTTPClient: newTestHTTPClient(handler),
	})
	if _, err := client.GetSiteList(context.Background()); err != nil {
		t.Fatalf("GetSiteList: %v", err)
	}
	for _, h := range seenHosts {
		if h != "mock.anker.local" {
			t.Fatalf("pinned BaseURL was overwritten by domain redirect: seen hosts=%v", seenHosts)
		}
	}
}

func TestClientConcurrentLoginSerialized(t *testing.T) {
	var loginCalls atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case PathLogin:
			loginCalls.Add(1)
			time.Sleep(15 * time.Millisecond)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"user_id":          "u1",
					"auth_token":       "shared-tok",
					"token_expires_at": time.Now().Add(time.Hour).UnixMilli(),
				},
			})
		case PathGetSiteList:
			if r.Header.Get("X-Auth-Token") != "shared-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"site_list": []any{}},
			})
		}
	})

	client := NewClient(ClientOptions{
		Email:      "bot@example.com",
		Password:   "pw",
		Country:    "DE",
		BaseURL:    "https://mock.anker.local",
		HTTPClient: newTestHTTPClient(handler),
	})

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := client.GetSiteList(context.Background())
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent GetSiteList error: %v", err)
		}
	}
	if got := loginCalls.Load(); got != 1 {
		t.Errorf("concurrent callers triggered %d logins, want 1 (prevent Anker session self-kickout)", got)
	}
}

func TestFlexFloatAndFlexInt64Sentinels(t *testing.T) {
	raw := `{"a":"--","b":"-","c":"N/A","d":"null","e":"200W","ts_ms":"1781523000123","ts_num":1781523000123}`
	var doc struct {
		A     FlexFloat `json:"a"`
		B     FlexFloat `json:"b"`
		C     FlexFloat `json:"c"`
		D     FlexFloat `json:"d"`
		E     FlexFloat `json:"e"`
		TsMs  FlexInt64 `json:"ts_ms"`
		TsNum FlexInt64 `json:"ts_num"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("unmarshal sentinel JSON: %v", err)
	}
	if doc.A.Set || doc.B.Set || doc.C.Set || doc.D.Set {
		t.Errorf("expected sentinels to be unset: %+v", doc)
	}
	if !doc.E.Set || doc.E.Value != 200 {
		t.Errorf("E = %+v, want 200", doc.E)
	}
	if !doc.TsMs.Set || doc.TsMs.Value != 1781523000123 || !doc.TsNum.Set || doc.TsNum.Value != 1781523000123 {
		t.Errorf("Ts = (%+v, %+v), want 1781523000123", doc.TsMs, doc.TsNum)
	}
}

func TestClientInvalidatesTokenAfterRetryExhaustedAndTruncatesErrors(t *testing.T) {
	t.Run("invalidates token after persistent 401", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case PathLogin:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"user_id":          "u1",
						"auth_token":       "bad-tok",
						"token_expires_at": time.Now().Add(time.Hour).UnixMilli(),
					},
				})
			case PathGetSiteList:
				w.WriteHeader(http.StatusUnauthorized)
			}
		})
		client := NewClient(ClientOptions{
			Email:      "bot@example.com",
			Password:   "pw",
			Country:    "DE",
			BaseURL:    "https://mock.anker.local",
			HTTPClient: newTestHTTPClient(handler),
		})
		_, err := client.GetSiteList(context.Background())
		var authErr *AuthError
		if !errors.As(err, &authErr) {
			t.Fatalf("expected AuthError, got %v", err)
		}
		if client.HasValidToken() {
			t.Error("expected token to be invalidated after final auth retry failure")
		}
	})

	t.Run("truncates oversized HTTP error body", func(t *testing.T) {
		hugeBody := strings.Repeat("x", 2048)
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case PathLogin:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"user_id":          "u1",
						"auth_token":       "ok-tok",
						"token_expires_at": time.Now().Add(time.Hour).UnixMilli(),
					},
				})
			case PathGetSiteList:
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(hugeBody))
			}
		})
		client := NewClient(ClientOptions{
			Email:      "bot@example.com",
			Password:   "pw",
			Country:    "DE",
			BaseURL:    "https://mock.anker.local",
			HTTPClient: newTestHTTPClient(handler),
		})
		_, err := client.GetSiteList(context.Background())
		if err == nil {
			t.Fatal("expected HTTP 502 error")
		}
		if len(err.Error()) > 400 || !strings.HasSuffix(err.Error(), "...") {
			t.Errorf("expected truncated error body, got len=%d: %q", len(err.Error()), err.Error())
		}
	})
}

func TestClientGetBindDevicesAndUpgradeRecord(t *testing.T) {
	var seenUpgradeBody map[string]any
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case PathLogin:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"user_id":          "u1",
					"auth_token":       "tok",
					"token_expires_at": time.Now().Add(time.Hour).UnixMilli(),
				},
			})
		case PathGetBindDevices:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"data": []map[string]any{
						{
							"device_sn":         "SN17C5TEST0001",
							"product_code":      "A17C5",
							"device_name":       "Solarbank 3 E2700 Pro",
							"device_sw_version": "v1.0.5.8",
						},
					},
				},
			})
		case PathGetUpgradeRecord:
			_ = json.NewDecoder(r.Body).Decode(&seenUpgradeBody)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"device_sn": "SN17C5TEST0001",
					"upgrade_record_list": []map[string]any{
						{
							"upgrade_time":    "2026-05-22 13:33:58",
							"upgrade_version": "v1.0.7.1",
							"pre_version":     "v1.0.5.8",
							"device_sn":       "SN17C5TEST0001",
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	client := NewClient(ClientOptions{
		Email:      "bot@example.com",
		Password:   "pw",
		Country:    "DE",
		BaseURL:    "https://mock.anker.local",
		HTTPClient: newTestHTTPClient(handler),
	})

	ctx := context.Background()
	devs, err := client.GetBindDevices(ctx)
	if err != nil {
		t.Fatalf("GetBindDevices: %v", err)
	}
	if len(devs) != 1 || devs[0].DeviceSWVersion != "v1.0.5.8" || devs[0].DeviceSN != "SN17C5TEST0001" {
		t.Fatalf("unexpected bind devices: %+v", devs)
	}

	recs, err := client.GetUpgradeRecord(ctx, "SN17C5TEST0001")
	if err != nil {
		t.Fatalf("GetUpgradeRecord: %v", err)
	}
	if len(recs) != 1 || recs[0].UpgradeVersion != "v1.0.7.1" {
		t.Fatalf("unexpected upgrade records: %+v", recs)
	}
	if seenUpgradeBody["device_sn"] != "SN17C5TEST0001" || seenUpgradeBody["type"] != float64(1) {
		t.Errorf("unexpected upgrade record request body: %+v", seenUpgradeBody)
	}
}
