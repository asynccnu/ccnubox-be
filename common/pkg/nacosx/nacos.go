package nacosx

import (
	"fmt"
	"log"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/nacos-group/nacos-sdk-go/v2/clients"
	"github.com/nacos-group/nacos-sdk-go/v2/common/constant"
	"github.com/nacos-group/nacos-sdk-go/v2/vo"
)

func GetConfigFromNacos(env string) (string, error) {
	dsn := os.Getenv(env)
	if dsn == "" {
		return "", fmt.Errorf("环境变量: %s 未设置", env)
	}

	server, port, namespace, user, pass, group, dataId := ParseNacosDSN(dsn)

	// The v1 client rejected both missing identifiers. The v2 client silently
	// defaults an empty group to DEFAULT_GROUP; retain the fail-fast contract
	// so a malformed PROD/PREV DSN cannot select a different configuration.
	if dataId == "" {
		log.Fatalf("拉取配置失败: 环境变量 %s 中缺少 dataId", env)
	}
	if group == "" {
		log.Fatalf("拉取配置失败: 环境变量 %s 中缺少 group", env)
	}

	serverConfigs := []constant.ServerConfig{
		{
			IpAddr: server,
			Port:   port,
			Scheme: "http",
		},
	}

	clientConfig := constant.ClientConfig{
		NamespaceId:         namespace,
		Username:            user,
		Password:            pass,
		TimeoutMs:           5000,
		NotLoadCacheAtStart: true,
		CacheDir:            "/tmp/nacos/cache",
		LogDir:              "/tmp/nacos/log",
	}

	configClient, err := clients.NewConfigClient(vo.NacosClientParam{
		ServerConfigs: serverConfigs,
		ClientConfig:  &clientConfig,
	})
	if err != nil {
		log.Fatal("初始化失败:", err)
	}

	// This adapter reads one startup config and does not register listeners.
	defer configClient.CloseClient()

	content, err := configClient.GetConfig(vo.ConfigParam{
		DataId: dataId,
		Group:  group,
	})
	if err != nil {
		log.Fatal("拉取配置失败:", err)
	}
	return content, nil
}

func ParseNacosDSN(dsn string) (server string, port uint64, ns, user, pass, group, dataId string) {

	parts := strings.SplitN(dsn, "?", 2)
	host := parts[0]
	params := url.Values{}

	if len(parts) == 2 {
		params, _ = url.ParseQuery(parts[1])
	}

	hostParts := strings.Split(host, ":")
	server = hostParts[0]
	if len(hostParts) > 1 {
		p, _ := strconv.Atoi(hostParts[1])
		port = uint64(p)
	} else {
		port = 8848
	}

	ns = params.Get("namespace")
	if ns == "" {
		ns = "public"
	}

	user = params.Get("username")
	pass = params.Get("password")
	group = params.Get("group")
	dataId = params.Get("dataId")
	return
}
