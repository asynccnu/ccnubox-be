package nacosx_test

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/asynccnu/ccnubox-be/common/bizpkg/conf"
	"github.com/asynccnu/ccnubox-be/common/pkg/nacosx"
	"github.com/nacos-group/nacos-sdk-go/v2/clients"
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

// TestNacosConfigIntegration is opt-in and requires a disposable, authenticated
// Nacos server and an existing non-public namespace. It only writes uniquely
// named test data in that namespace; do not target a production server.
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
	config, err := clients.NewConfigClient(vo.NacosClientParam{
		ServerConfigs: []constant.ServerConfig{{IpAddr: host, Port: port, Scheme: "http"}},
		ClientConfig: &constant.ClientConfig{
			NamespaceId: ns, Username: user, Password: pass, TimeoutMs: 5000,
			NotLoadCacheAtStart: true, DisableUseSnapShot: true,
			CacheDir: filepath.Join(cacheDir, "cache"), LogDir: filepath.Join(cacheDir, "log"),
		},
	})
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
	local := filepath.Join(t.TempDir(), "fallback.yaml")
	if err := os.WriteFile(local, []byte("message: local-fallback\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg = conf.InitConfig[serverConfig]("CCNUBOX_NACOS_MIGRATION_TEST_DSN", local)
	if cfg.Message != "local-fallback" {
		t.Fatal("startup loader did not preserve local fallback on missing remote configuration")
	}
}
