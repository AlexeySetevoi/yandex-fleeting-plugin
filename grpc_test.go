package yandex

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/hashicorp/go-hclog"

	"gitlab.com/gitlab-org/fleeting/fleeting"
	"gitlab.com/gitlab-org/fleeting/fleeting/plugin"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"

	"github.com/AlexeySetevoi/yandex-fleeting-plugin/internal/yandexapi"
)

const servePluginEnv = "YANDEX_TEST_SERVE_PLUGIN"

// TestMain: с servePluginEnv тестовый бинарь сам становится плагином — так
// TestPartialSuccessOverGRPC обходится без сборки отдельного.
func TestMain(m *testing.M) {
	if os.Getenv(servePluginEnv) == "" {
		os.Exit(m.Run())
	}

	fake := &fakeCompute{deleteErr: map[string]error{"stuck": errors.New("too many active operations")}}
	fake.create = failEverySecond()
	newCompute = func(context.Context, string) (yandexapi.Compute, error) { return fake, nil }
	plugin.Serve(&InstanceGroup{})
}

// gRPC вместе с ошибкой ответ не передаёт: раннер увидел бы 0 принятых ВМ и
// заказал бы всю пачку ещё раз. Проверяем то, что доходит до раннера.
func TestPartialSuccessOverGRPC(t *testing.T) {
	t.Setenv(servePluginEnv, "1")

	runner, err := fleeting.RunPlugin(os.Args[0], []byte(`{
		"name": "runner", "folder_id": "folder-1", "zone": "ru-central1-a", "subnet_id": "subnet-a",
		"cores": 2, "memory_gb": 4, "image_id": "image-1", "disk_size_gb": 30
	}`), fleeting.WithPluginLogger(hclog.NewNullLogger()))
	if err != nil {
		t.Fatalf("RunPlugin() = %v", err)
	}
	defer runner.Kill()

	g := runner.InstanceGroup()
	if _, err := g.Init(t.Context(), hclog.NewNullLogger(), provider.Settings{}); err != nil {
		t.Fatalf("Init() = %v", err)
	}

	if succeeded, err := g.Increase(t.Context(), 4); err != nil || succeeded != 2 {
		t.Fatalf("Increase() = %d, %v, want 2 accepted instances", succeeded, err)
	}
	if deleted, err := g.Decrease(t.Context(), []string{"ok", "stuck"}); err != nil || !slices.Equal(deleted, []string{"ok"}) {
		t.Fatalf("Decrease() = %v, %v, want [ok]", deleted, err)
	}
	if _, err := g.Decrease(t.Context(), []string{"stuck"}); err == nil {
		t.Fatal("Decrease() = nil although nothing was deleted")
	}
}
