package nacosx_test

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/asynccnu/ccnubox-be/common/bizpkg/conf"
	"github.com/asynccnu/ccnubox-be/common/pkg/nacosx"
	"github.com/nacos-group/nacos-sdk-go/v2/clients"
	"github.com/nacos-group/nacos-sdk-go/v2/clients/config_client"
	"github.com/nacos-group/nacos-sdk-go/v2/common/constant"
	"github.com/nacos-group/nacos-sdk-go/v2/vo"
)

func TestParseNacosDSN(t *testing.T) {
	host, port, namespace, username, password, group, dataID := nacosx.ParseNacosDSN("localhost?username=test&password=p%26%2B%3F&group=PREV&dataId=foo.yaml")
	if host != "localhost" || port != 8848 || namespace != "public" || username != "test" || password != "p&+?" || group != "PREV" || dataID != "foo.yaml" {
		t.Fatal("DSN defaults or query decoding changed")
	}
	host, port, namespace, _, _, _, _ = nacosx.ParseNacosDSN("127.0.0.1:18848?namespace=isolated")
	if host != "127.0.0.1" || port != 18848 || namespace != "isolated" {
		t.Fatal("explicit DSN address or namespace changed")
	}
}

// TestInvalidNacosDSNFailsFast runs the startup adapter in a subprocess because
// the established contract is process exit for malformed remote configuration.
func TestInvalidNacosDSNFailsFast(t *testing.T) {
	const childEnv = "CCNUBOX_NACOS_INVALID_DSN_TEST_CHILD"
	if dsn := os.Getenv(childEnv); dsn != "" {
		host, _, _, _, _, group, dataID := nacosx.ParseNacosDSN(dsn)
		if host != "127.0.0.1" || (group != "" && dataID != "") {
			t.Fatal("invalid DSN subprocess requires loopback and a missing identifier")
		}
		_, _ = nacosx.GetConfigFromNacos(childEnv)
		t.Fatal("malformed configuration unexpectedly returned")
	}
	for _, tc := range []struct{ dsn, missing string }{
		{"127.0.0.1:1?namespace=isolated&dataId=config.yaml", "group"},
		{"127.0.0.1:1?namespace=isolated&group=PREV", "dataId"},
	} {
		t.Run(tc.missing, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestInvalidNacosDSNFailsFast$")
			cmd.Env = append(os.Environ(), childEnv+"="+tc.dsn)
			output, err := cmd.CombinedOutput()
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 || !strings.Contains(string(output), "中缺少 "+tc.missing) {
				t.Fatalf("expected fail-fast for empty %s before connecting: err=%v", tc.missing, err)
			}
		})
	}
}

const missingConfigChildEnv = "CCNUBOX_NACOS_MISSING_CONFIG_TEST_CHILD"

// TestMissingRemoteConfigFailsWithoutLocal is the subprocess used by the
// integration test to verify the startup loader's fatal-without-fallback path.
func TestMissingRemoteConfigFailsWithoutLocal(t *testing.T) {
	dsn := os.Getenv(missingConfigChildEnv)
	if dsn == "" {
		t.Skip("integration subprocess only")
	}
	host, _, _, _, _, _, _ := nacosx.ParseNacosDSN(dsn)
	if host != "127.0.0.1" {
		t.Fatal("integration subprocess requires a loopback server")
	}
	type serverConfig struct{ Message string }
	_ = conf.InitConfig[serverConfig](missingConfigChildEnv, filepath.Join(t.TempDir(), "absent.yaml"))
	t.Fatal("missing remote and local configuration unexpectedly returned")
}

// TestNacosConfigIntegration is opt-in and requires a disposable, authenticated
// Nacos server and an existing non-public namespace. It only writes uniquely
// named test data in that namespace and public; do not target production.
func TestNacosConfigIntegration(t *testing.T) {
	addr := os.Getenv("NACOS_MIGRATION_ADDR")
	if addr == "" {
		t.Skip("set NACOS_MIGRATION_ADDR for an isolated Nacos integration test")
	}
	host, portString, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" {
		t.Fatal("integration server must be a loopback IPv4 address with explicit port")
	}
	port, err := strconv.ParseUint(portString, 10, 16)
	if err != nil {
		t.Fatal("invalid integration server port")
	}
	ns := os.Getenv("NACOS_MIGRATION_NAMESPACE")
	user := os.Getenv("NACOS_MIGRATION_USERNAME")
	pass := os.Getenv("NACOS_MIGRATION_PASSWORD")
	if ns == "" || ns == "public" || user == "" || pass == "" {
		t.Fatal("integration requires explicit private namespace and credentials")
	}
	cacheDir := t.TempDir()
	newPublisher := func(namespace string) (config_client.IConfigClient, error) {
		return clients.NewConfigClient(vo.NacosClientParam{
			ServerConfigs: []constant.ServerConfig{{IpAddr: host, Port: port, Scheme: "http"}},
			ClientConfig: &constant.ClientConfig{
				NamespaceId: namespace, Username: user, Password: pass, TimeoutMs: 5000,
				NotLoadCacheAtStart: true, DisableUseSnapShot: true,
				CacheDir: filepath.Join(cacheDir, "cache"), LogDir: filepath.Join(cacheDir, "log"),
			},
		})
	}
	config, err := newPublisher(ns)
	if err != nil {
		t.Fatalf("initialize integration publisher: %v", err)
	}
	t.Cleanup(config.CloseClient)
	dataID := fmt.Sprintf("ccnubox-sdk-migration-%d.yaml", time.Now().UnixNano())
	const group = "CCNUBOX_SDK_MIGRATION"
	const content = "message: isolated-nacos-config\n"
	param := vo.ConfigParam{DataId: dataID, Group: group, Content: content}
	published, err := config.PublishConfig(param)
	if err != nil || !published {
		t.Fatalf("publish integration fixture: published=%v err=%v", published, err)
	}
	t.Cleanup(func() {
		if ok, err := config.DeleteConfig(param); err != nil || !ok {
			t.Errorf("delete integration fixture: deleted=%v err=%v", ok, err)
		}
	})

	setDSN := func(group, dataID string) {
		t.Helper()
		params := url.Values{"namespace": {ns}, "username": {user}, "password": {pass}, "group": {group}, "dataId": {dataID}}
		t.Setenv("CCNUBOX_NACOS_MIGRATION_TEST_DSN", addr+"?"+params.Encode())
	}
	setDSN(group, dataID)
	got, err := nacosx.GetConfigFromNacos("CCNUBOX_NACOS_MIGRATION_TEST_DSN")
	if err != nil || got != content {
		t.Fatalf("read integration fixture: err=%v content matches=%v", err, got == content)
	}
	type serverConfig struct{ Message string }
	cfg := conf.InitConfig[serverConfig]("CCNUBOX_NACOS_MIGRATION_TEST_DSN")
	if cfg.Message != "isolated-nacos-config" {
		t.Fatal("startup loader did not decode remote YAML")
	}

	// A different group with the same data ID must not see the fixture. The
	// SDK returns an empty config on absence; the startup loader uses local YAML.
	setDSN(group+"_OTHER", dataID)
	got, err = nacosx.GetConfigFromNacos("CCNUBOX_NACOS_MIGRATION_TEST_DSN")
	if err != nil || got != "" {
		t.Fatalf("missing config must be empty: err=%v empty=%v", err, got == "")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestMissingRemoteConfigFailsWithoutLocal$")
	cmd.Env = append(os.Environ(), missingConfigChildEnv+"="+os.Getenv("CCNUBOX_NACOS_MIGRATION_TEST_DSN"))
	output, err := cmd.CombinedOutput()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 || !strings.Contains(string(output), "Nacos 失败，且本地配置文件读取失败") {
		t.Fatalf("missing remote and local config must fail startup: err=%v", err)
	}
	local := filepath.Join(t.TempDir(), "fallback.yaml")
	if err := os.WriteFile(local, []byte("message: local-fallback\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg = conf.InitConfig[serverConfig]("CCNUBOX_NACOS_MIGRATION_TEST_DSN", local)
	if cfg.Message != "local-fallback" {
		t.Fatal("startup loader did not preserve local fallback on missing remote configuration")
	}

	// The original DSN parser defaults to the literal "public". Publish via
	// the SDK's documented empty namespace and check both explicit and omitted
	// namespace in the actual application adapter (same group/dataId as above).
	public, err := newPublisher("")
	if err != nil {
		t.Fatalf("initialize public integration publisher: %v", err)
	}
	t.Cleanup(public.CloseClient)
	const publicContent = "message: isolated-public-config\n"
	publicParam := vo.ConfigParam{DataId: dataID, Group: group, Content: publicContent}
	if ok, err := public.PublishConfig(publicParam); err != nil || !ok {
		t.Fatalf("publish public integration fixture: published=%v err=%v", ok, err)
	}
	t.Cleanup(func() {
		if ok, err := public.DeleteConfig(publicParam); err != nil || !ok {
			t.Errorf("delete public integration fixture: deleted=%v err=%v", ok, err)
		}
	})
	for _, explicit := range []bool{true, false} {
		params := url.Values{"username": {user}, "password": {pass}, "group": {group}, "dataId": {dataID}}
		if explicit {
			params.Set("namespace", "public")
		}
		t.Setenv("CCNUBOX_NACOS_MIGRATION_TEST_DSN", addr+"?"+params.Encode())
		got, err = nacosx.GetConfigFromNacos("CCNUBOX_NACOS_MIGRATION_TEST_DSN")
		if err != nil || got != publicContent {
			t.Fatalf("read public config (explicit=%v): err=%v content matches=%v", explicit, err, got == publicContent)
		}
	}
	setDSN(group, dataID)
	got, err = nacosx.GetConfigFromNacos("CCNUBOX_NACOS_MIGRATION_TEST_DSN")
	if err != nil || got != content {
		t.Fatalf("public fixture must not shadow private config: err=%v content matches=%v", err, got == content)
	}
}
