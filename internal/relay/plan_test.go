package relay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gm "garmin-openwa-relay/internal/hermes"
)

// writeSessionIn writes a saved Garmin session for phone into dir.
func writeSessionIn(t *testing.T, dir, phone string) {
	t.Helper()
	claims, err := json.Marshal(map[string]string{"sub": phone})
	require.NoError(t, err)
	enc := base64.RawURLEncoding.EncodeToString
	tok := enc([]byte(`{"alg":"none"}`)) + "." + enc(claims) + ".sig"
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "hermes_credentials.json"),
		[]byte(`{"access_token":"`+tok+`","refresh_token":"r","instance_id":"i"}`), 0o600))
}

type fakePlanClient struct {
	devices    []gm.InReachDevice
	caps       []gm.UserCapability
	devErr     error
	capErr     error
	deviceHits int
}

func (f *fakePlanClient) FindMyDevices(context.Context) ([]gm.InReachDevice, error) {
	f.deviceHits++
	return f.devices, f.devErr
}

func (f *fakePlanClient) GetUserCapabilities(context.Context) ([]gm.UserCapability, error) {
	return f.caps, f.capErr
}

func activeDevice() gm.InReachDevice {
	return gm.InReachDevice{IMEI: "300000000000001", UnitID: "1234567890", DeviceType: "inReach",
		SatelliteSubscriptionStatus: "ACTIVE"}
}

func testPlanChecker(fc *fakePlanClient) (*planChecker, *[]string) {
	opened := &[]string{}
	p := newPlanChecker(discardLog())
	p.open = func(_ context.Context, dir string) (planClient, string, error) {
		*opened = append(*opened, dir)
		return fc, "+4798765432", nil
	}
	return p, opened
}

func TestPlanStatusNotConfigured(t *testing.T) {
	p, opened := testPlanChecker(&fakePlanClient{})
	st := p.Status(context.Background(), PlanConfig{}, false)
	assert.False(t, st.Configured)
	assert.Empty(t, st.Error)
	assert.Empty(t, *opened, "no plan account, no Garmin call")
}

func TestPlanStatusNotLoggedIn(t *testing.T) {
	p, opened := testPlanChecker(&fakePlanClient{})
	st := p.Status(context.Background(), PlanConfig{Phone: "+4798765432", SessionDir: t.TempDir()}, false)
	assert.True(t, st.Configured)
	assert.False(t, st.LoggedIn)
	assert.Contains(t, st.Error, "not logged in")
	assert.Empty(t, *opened)
}

func TestPlanStatusSessionForAnotherPhone(t *testing.T) {
	dir := t.TempDir()
	writeSessionIn(t, dir, "+4711111111")
	p, opened := testPlanChecker(&fakePlanClient{})
	st := p.Status(context.Background(), PlanConfig{Phone: "+4798765432", SessionDir: dir}, false)
	assert.False(t, st.LoggedIn)
	assert.Contains(t, st.Error, "+4711111111")
	assert.Empty(t, *opened)
}

func TestPlanStatusReadsDevicesAndCaches(t *testing.T) {
	dir := t.TempDir()
	writeSessionIn(t, dir, "+4798765432")
	fc := &fakePlanClient{
		devices: []gm.InReachDevice{activeDevice()},
		caps:    []gm.UserCapability{{Capability: "PREMIUM_MESSAGING", UserHasCapability: true}},
	}
	p, opened := testPlanChecker(fc)
	cfg := PlanConfig{Phone: "+47 987 65 432", SessionDir: dir}

	st := p.Status(context.Background(), cfg, false)
	require.Empty(t, st.Error)
	assert.True(t, st.LoggedIn)
	require.Len(t, st.Devices, 1)
	assert.Equal(t, PlanDevice{Type: "inReach", IMEI: "300000000000001", UnitID: "1234567890", Status: "ACTIVE"}, st.Devices[0])
	assert.True(t, st.Capabilities["PREMIUM_MESSAGING"])
	assert.False(t, st.CheckedAt.IsZero())

	p.Status(context.Background(), cfg, false)
	assert.Equal(t, 1, fc.deviceHits, "a recent result is reused")
	p.Status(context.Background(), cfg, true)
	assert.Equal(t, 2, fc.deviceHits, "refresh forces a new check")
	assert.Len(t, *opened, 1, "the session is loaded once")
	assert.Equal(t, filepath.Clean(dir), (*opened)[0], "only the plan session directory is opened")

	p.last.CheckedAt = time.Now().Add(-planCacheTTL - time.Second)
	p.Status(context.Background(), cfg, false)
	assert.Equal(t, 3, fc.deviceHits, "an old result is checked again")
}

func TestPlanStatusErrors(t *testing.T) {
	dir := t.TempDir()
	writeSessionIn(t, dir, "+4798765432")
	cfg := PlanConfig{Phone: "+4798765432", SessionDir: dir}

	fc := &fakePlanClient{devErr: errors.New("boom")}
	p, _ := testPlanChecker(fc)
	st := p.Status(context.Background(), cfg, false)
	assert.Contains(t, st.Error, "reading the devices: boom")
	assert.Nil(t, p.last, "failures are not cached")

	fc = &fakePlanClient{devices: []gm.InReachDevice{activeDevice()}, capErr: errors.New("nope")}
	p, _ = testPlanChecker(fc)
	st = p.Status(context.Background(), cfg, false)
	assert.Empty(t, st.Error, "the devices still show when the capabilities fail")
	assert.Len(t, st.Devices, 1)
	assert.Nil(t, st.Capabilities)

	p, _ = testPlanChecker(&fakePlanClient{})
	p.open = func(context.Context, string) (planClient, string, error) { return nil, "", errors.New("expired") }
	st = p.Status(context.Background(), cfg, false)
	assert.Contains(t, st.Error, "loading the plan session: expired")
}

func TestPlanConfigValidation(t *testing.T) {
	ok := PlanConfig{Phone: "+4798765432", SessionDir: "./plan-session"}
	assert.NoError(t, ok.check("./sessions"))
	assert.NoError(t, PlanConfig{}.check("./sessions"), "empty phone turns the check off")

	err := PlanConfig{Phone: "+4798765432", SessionDir: "sessions/"}.check("./sessions")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must differ from garmin.session_dir")

	assert.Error(t, PlanConfig{Phone: "not a phone", SessionDir: "./p"}.check("./sessions"))
	assert.Error(t, PlanConfig{Phone: "+4798765432"}.check("./sessions"))
}

func TestLoadResolvesPlanSessionDir(t *testing.T) {
	path := writeExampleConfig(t, "http://openwa:2785")
	cfg, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(filepath.Dir(path), "plan-session"), cfg.Plan.SessionDir)
	assert.Empty(t, cfg.Plan.Phone)
	require.NoError(t, cfg.Validate())
}

func TestAdminPlanLoginKeepsTheRelaySession(t *testing.T) {
	path := writeExampleConfig(t, "http://openwa:2785")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	data = []byte(strings.Replace(string(data), "# plan:\n#   phone: \"+4798765432\"\n#   session_dir: \"./plan-session\"",
		"plan:\n  phone: \"+4798765432\"\n  session_dir: \"./plan-session\"", 1))
	require.NoError(t, os.WriteFile(path, data, 0o600))
	cfg, err := Load(path)
	require.NoError(t, err)
	require.Equal(t, "+4798765432", cfg.Plan.Phone, "the example's plan block was turned on")

	a := NewAdmin(path, AdminConfig{}, "test", nil, discardLog())
	var dirs []string
	fl := &fakeLogin{}
	a.newAuth = func(dir string) garminLogin { dirs = append(dirs, dir); return fl }
	fc := &fakePlanClient{devices: []gm.InReachDevice{activeDevice()}}
	a.plan.open = func(context.Context, string) (planClient, string, error) { return fc, "+4798765432", nil }
	c := adminClient{t: t, h: a.Handler()}

	rec := c.do(http.MethodGet, "/api/plan", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"logged_in":false`)

	assert.Equal(t, http.StatusConflict, c.do(http.MethodPost, "/api/plan/login/confirm", map[string]string{"code": "123456"}).Code)
	rec = c.do(http.MethodPost, "/api/plan/login/request", map[string]string{})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "+4798765432")
	require.Equal(t, []string{cfg.Plan.SessionDir}, dirs, "the plan login uses its own directory")
	assert.NotEqual(t, sessionDirOf(cfg), dirs[0])

	rec = c.do(http.MethodPost, "/api/plan/login/confirm", map[string]string{"code": "123456"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "+4798765432", fl.confirmed)
	select {
	case <-a.RestartRequested():
		t.Fatal("a plan login must not restart the relay")
	default:
	}

	// The fake login writes no file: put the session there like a real one would.
	writeSessionIn(t, cfg.Plan.SessionDir, "+4798765432")
	rec = c.do(http.MethodGet, "/api/plan?refresh=1", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var st PlanStatus
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &st))
	assert.True(t, st.LoggedIn)
	require.Len(t, st.Devices, 1)
	assert.Equal(t, "ACTIVE", st.Devices[0].Status)
}

func TestAdminPlanLoginNeedsPlanPhone(t *testing.T) {
	path := writeExampleConfig(t, "http://openwa:2785")
	a := NewAdmin(path, AdminConfig{}, "test", nil, discardLog())
	a.newAuth = func(string) garminLogin { t.Fatal("no login without plan.phone"); return nil }
	c := adminClient{t: t, h: a.Handler()}
	rec := c.do(http.MethodPost, "/api/plan/login/request", map[string]string{})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "plan.phone")

	rec = c.do(http.MethodGet, "/api/plan", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"configured":false`)
}

func TestCheckPhone(t *testing.T) {
	for _, ok := range []string{"+32474294811", "+32 474 29 48 11", "+32 (474) 29-48-11", "+1.555.123.4567", "+4712345678"} {
		assert.NoError(t, CheckPhone("phone", ok), ok)
	}
	for in, want := range map[string]string{
		"":                  "is empty",
		"0474294811":        "no country code",
		"32474294811":       "no country code",
		"0032474294811":     "write + instead of 00",
		"+0474294811":       "not a valid international number",
		"+3247429481100000": "not a valid international number",
		"+32":               "not a valid international number",
		"+32 474 abc":       "not a valid international number",
		"+32+474294811":     "not a valid international number",
	} {
		err := CheckPhone("phone", in)
		if assert.Error(t, err, in) {
			assert.Contains(t, err.Error(), want, in)
		}
	}
	assert.Equal(t, "+32474294811", NormalizePhone("  +32 (474) 29-48.11 "))
}

func TestValidateRejectsPhoneWithoutCountryCode(t *testing.T) {
	cfg, err := Load(writeExampleConfig(t, "http://openwa:2785"))
	require.NoError(t, err)

	cfg.Garmin.Phone = "0474294811"
	err = cfg.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "garmin.phone")

	cfg.Garmin.Phone = "+4712345678"
	cfg.Plan.Phone = "474294811"
	err = cfg.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "plan.phone")
}

func TestLoadNormalizesPhones(t *testing.T) {
	path := writeExampleConfig(t, "http://openwa:2785")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	data = []byte(strings.Replace(string(data), `phone: "+4712345678"`, `phone: " +47 123 45 678 "`, 1))
	require.NoError(t, os.WriteFile(path, data, 0o600))
	cfg, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, "+4712345678", cfg.Garmin.Phone)
}

func TestAdminLoginRejectsPhoneWithoutCountryCode(t *testing.T) {
	path := writeExampleConfig(t, "http://openwa:2785")
	a := NewAdmin(path, AdminConfig{}, "test", nil, discardLog())
	called := false
	a.newAuth = func(string) garminLogin { called = true; return &fakeLogin{} }
	rec := adminClient{t: t, h: a.Handler()}.do(http.MethodPost, "/api/garmin/login/request", map[string]string{"phone": "0474294811"})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "country code")
	assert.False(t, called, "no SMS is requested for a bad number")
}
