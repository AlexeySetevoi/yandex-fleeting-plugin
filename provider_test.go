package yandex

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"

	"gitlab.com/gitlab-org/fleeting/fleeting/provider"

	"github.com/AlexeySetevoi/yandex-fleeting-plugin/internal/yandexapi"
)

// fakeCompute — yandexapi.Compute в памяти. create решает судьбу запроса сразу
// (квота, права), opErr — судьбу уже принятой операции (нехватка ресурсов
// зоны); пока hold не закрыт, операции не завершаются. Все запросы на создание
// и удаление записываются.
type fakeCompute struct {
	mu sync.Mutex

	instances []yandexapi.Instance
	create    func(req yandexapi.CreateInstanceRequest) error
	opErr     func(req yandexapi.CreateInstanceRequest) error
	hold      chan struct{}
	deleteErr map[string]error
	listErr   error
	onList    func() // зовётся, когда снимок списка уже снят
	images    map[string]string

	created      []yandexapi.CreateInstanceRequest
	deleted      []string
	imageLookups int
	waits        atomic.Int32
	closed       bool
}

type fakeOperation struct {
	instance yandexapi.Instance
	err      error
	hold     chan struct{}
	waits    *atomic.Int32
}

func (o *fakeOperation) InstanceID() string { return o.instance.ID }

func (o *fakeOperation) Wait(ctx context.Context) (*yandexapi.Instance, error) {
	o.waits.Add(1)
	if o.hold != nil {
		select {
		case <-o.hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if o.err != nil {
		return nil, o.err
	}

	instance := o.instance
	instance.Status = yandexapi.StatusRunning
	return &instance, nil
}

func (f *fakeCompute) ListInstances(_ context.Context, _ string) ([]yandexapi.Instance, error) {
	f.mu.Lock()
	instances, err, onList := f.instances, f.listErr, f.onList
	f.mu.Unlock()

	if onList != nil {
		onList()
	}
	return instances, err
}

func (f *fakeCompute) GetInstance(_ context.Context, id string) (*yandexapi.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, instance := range f.instances {
		if instance.ID == id {
			return &instance, nil
		}
	}
	return nil, fmt.Errorf("%w: instance %s", yandexapi.ErrNotFound, id)
}

func (f *fakeCompute) CreateInstance(_ context.Context, req yandexapi.CreateInstanceRequest) (yandexapi.CreateOperation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.created = append(f.created, req)
	if f.create != nil {
		if err := f.create(req); err != nil {
			return nil, err
		}
	}

	// как в облаке: принятый запрос сразу даёт инстанс в PROVISIONING
	instance := yandexapi.Instance{
		ID:     fmt.Sprintf("id-%d", len(f.created)),
		Name:   req.Name,
		Status: yandexapi.StatusProvisioning,
		Labels: req.Labels,
	}
	f.instances = append(f.instances, instance)

	op := &fakeOperation{instance: instance, hold: f.hold, waits: &f.waits}
	if f.opErr != nil {
		op.err = f.opErr(req)
	}
	return op, nil
}

func (f *fakeCompute) DeleteInstance(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if err := f.deleteErr[id]; err != nil {
		return err
	}
	f.deleted = append(f.deleted, id)
	return nil
}

func (f *fakeCompute) LatestImageByFamily(_ context.Context, folderID, family string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.imageLookups++
	id, ok := f.images[folderID+"/"+family]
	if !ok {
		return "", fmt.Errorf("%w: image family %s/%s", yandexapi.ErrNotFound, folderID, family)
	}
	return id, nil
}

func (f *fakeCompute) Close(_ context.Context) error {
	f.closed = true
	return nil
}

func validGroup() *InstanceGroup {
	return &InstanceGroup{
		Name:       "runner",
		FolderID:   "folder-1",
		Zone:       "ru-central1-a",
		SubnetID:   "subnet-a",
		Cores:      2,
		MemoryGB:   4,
		ImageID:    "image-1",
		DiskSizeGB: 30,
	}
}

// initGroup прогоняет настоящий Init с подменённым клиентом.
func initGroup(t *testing.T, g *InstanceGroup, fake *fakeCompute, settings provider.Settings) {
	t.Helper()

	orig := newCompute
	newCompute = func(context.Context, string) (yandexapi.Compute, error) { return fake, nil }
	t.Cleanup(func() { newCompute = orig })

	if _, err := g.Init(context.Background(), hclog.NewNullLogger(), settings); err != nil {
		t.Fatalf("Init() = %v", err)
	}
	// гасит фоновые горутины watch, чтобы они не переживали тест
	t.Cleanup(func() { _ = g.Shutdown(context.Background()) })
}

// captureLogs — чтение только после g.watchers.Wait().
func captureLogs(g *InstanceGroup) *bytes.Buffer {
	logs := &bytes.Buffer{}
	g.log = hclog.New(&hclog.LoggerOptions{Output: logs})
	return logs
}

func TestInitProviderInfo(t *testing.T) {
	g := validGroup()

	orig := newCompute
	newCompute = func(context.Context, string) (yandexapi.Compute, error) { return &fakeCompute{}, nil }
	t.Cleanup(func() { newCompute = orig })

	info, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{})
	if err != nil {
		t.Fatalf("Init() = %v", err)
	}
	if info.ID != "yandex/folder-1/runner" {
		t.Fatalf("ProviderInfo.ID = %q", info.ID)
	}
	// раннер пишет их в лог при старте — по ним видно, какая сборка плагина стоит
	if info.Version == "" || info.BuildInfo == "" {
		t.Fatalf("ProviderInfo version = %q, build info = %q, want both set", info.Version, info.BuildInfo)
	}
}

func TestUpdateFiltersByLabel(t *testing.T) {
	fake := &fakeCompute{instances: []yandexapi.Instance{
		{ID: "a", Status: yandexapi.StatusRunning, Labels: map[string]string{labelGroup: "runner"}},
		{ID: "b", Status: yandexapi.StatusProvisioning, Labels: map[string]string{labelGroup: "runner"}},
		{ID: "c", Status: yandexapi.StatusRunning, Labels: map[string]string{labelGroup: "other"}},
		// имя похоже, но label нет — не наш
		{ID: "d", Name: "runner-aaaa1111", Status: yandexapi.StatusRunning},
		{ID: "e", Status: "SOMETHING_NEW", Labels: map[string]string{labelGroup: "runner"}},
		{ID: "f", Status: yandexapi.StatusStopped, Labels: map[string]string{labelGroup: "runner"}},
	}}

	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})

	got := map[string]provider.State{}
	if err := g.Update(context.Background(), func(instance string, state provider.State) {
		got[instance] = state
	}); err != nil {
		t.Fatalf("Update() = %v", err)
	}

	want := map[string]provider.State{
		"a": provider.StateRunning,
		"b": provider.StateCreating,
		// незнакомый статус остаётся в учёте
		"e": provider.StateCreating,
		// сломанную удаляем сами
		"f": provider.StateDeleting,
	}
	if len(got) != len(want) {
		t.Fatalf("Update() reported %v, want %v", got, want)
	}
	for id, state := range want {
		if got[id] != state {
			t.Fatalf("Update() state[%s] = %q, want %q", id, got[id], state)
		}
	}
	if len(fake.deleted) != 1 || fake.deleted[0] != "f" {
		t.Fatalf("deleted = %v, want [f]", fake.deleted)
	}
}

func updateStates(t *testing.T, g *InstanceGroup) map[string]provider.State {
	t.Helper()
	got := map[string]provider.State{}
	if err := g.Update(context.Background(), func(id string, state provider.State) { got[id] = state }); err != nil {
		t.Fatalf("Update() = %v", err)
	}
	return got
}

// ВМ откатилась раньше, чем её увидел Update: fleeting ждёт её id вечно и при
// max_instances = 1 больше ничего не закажет. Такую отдаём один раз.
func TestUpdateReportsVanishedInstanceOnce(t *testing.T) {
	fake := &fakeCompute{}
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})

	if succeeded, err := g.Increase(context.Background(), 2); err != nil || succeeded != 2 {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}
	fake.instances = fake.instances[1:] // id-1 откатилась

	// неудачный List ничего не забывает
	fake.listErr = errors.New("unavailable")
	if err := g.Update(context.Background(), func(string, provider.State) {}); err == nil {
		t.Fatal("Update() = nil, want the list error")
	}
	fake.listErr = nil

	want := map[string]provider.State{"id-1": provider.StateCreating, "id-2": provider.StateCreating}
	if got := updateStates(t, g); !maps.Equal(got, want) {
		t.Fatalf("Update() = %v, want %v", got, want)
	}

	fake.instances = nil
	if got := updateStates(t, g); len(got) != 0 {
		t.Fatalf("second Update() = %v, want both instances forgotten", got)
	}
}

// ВМ, принятая уже после снимка списка, — не пропавшая: решаем на следующем Update.
func TestUpdateIgnoresInstanceAcceptedDuringList(t *testing.T) {
	fake := &fakeCompute{}
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})

	fake.onList = func() {
		if succeeded, err := g.Increase(context.Background(), 1); err != nil || succeeded != 1 {
			t.Errorf("Increase() = %d, %v", succeeded, err)
		}
	}
	if got := updateStates(t, g); len(got) != 0 {
		t.Fatalf("Update() = %v, want nothing", got)
	}

	fake.onList, fake.instances = nil, nil
	if got := updateStates(t, g); got["id-1"] != provider.StateCreating {
		t.Fatalf("next Update() = %v, want id-1 creating", got)
	}
}

// Сломанную ВМ Update удаляет сам и повторяет не чаще brokenDeleteRetry,
// пока облако её не уберёт; ошибка удаления Update не валит.
func TestUpdateDeletesBrokenInstances(t *testing.T) {
	now := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	fake := &fakeCompute{
		instances: []yandexapi.Instance{
			{ID: "stopped", Status: yandexapi.StatusStopped, Labels: map[string]string{labelGroup: "runner"}},
			{ID: "fail", Status: yandexapi.StatusCrashed, Labels: map[string]string{labelGroup: "runner"}},
			{ID: "ok", Status: yandexapi.StatusRunning, Labels: map[string]string{labelGroup: "runner"}},
		},
		deleteErr: map[string]error{"fail": errors.New("too many active operations")},
	}

	g := validGroup()
	g.now = func() time.Time { return now }
	initGroup(t, g, fake, provider.Settings{})

	update := func() map[string]provider.State {
		t.Helper()
		got := map[string]provider.State{}
		if err := g.Update(context.Background(), func(id string, state provider.State) { got[id] = state }); err != nil {
			t.Fatalf("Update() = %v", err)
		}
		return got
	}

	got := update()
	if got["stopped"] != provider.StateDeleting || got["fail"] != provider.StateDeleting || got["ok"] != provider.StateRunning {
		t.Fatalf("Update() = %v", got)
	}
	if !slices.Equal(fake.deleted, []string{"stopped"}) {
		t.Fatalf("deleted = %v, want [stopped]", fake.deleted)
	}

	now = now.Add(brokenDeleteRetry / 2)
	update()
	if len(fake.deleted) != 1 {
		t.Fatalf("deleted again before retry interval: %v", fake.deleted)
	}

	delete(fake.deleteErr, "fail")
	now = now.Add(brokenDeleteRetry)
	update()
	if !slices.Equal(fake.deleted, []string{"stopped", "stopped", "fail"}) {
		t.Fatalf("deleted = %v, want [stopped stopped fail]", fake.deleted)
	}

	// ВМ ушли — учёт по ним забыт
	fake.instances = fake.instances[2:]
	update()
	if len(g.deleting) != 0 {
		t.Fatalf("deleting = %v, want empty", g.deleting)
	}
}

// О незнакомом статусе пишем один раз и ещё раз, когда он сменится.
func TestUpdateWarnsAboutUnrecognizedStatusOnce(t *testing.T) {
	labels := map[string]string{labelGroup: "runner"}
	fake := &fakeCompute{}
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})
	logs := captureLogs(g)

	for i, step := range []struct {
		status string // пусто — ВМ нет в списке
		warned bool
	}{
		{status: "NEW_1", warned: true},
		{status: "NEW_1"},
		{status: "NEW_2", warned: true},
		{status: "NEW_2"},
		{},
	} {
		fake.instances = nil
		if step.status != "" {
			fake.instances = []yandexapi.Instance{{ID: "a", Status: step.status, Labels: labels}}
		}
		logs.Reset()
		if err := g.Update(context.Background(), func(string, provider.State) {}); err != nil {
			t.Fatalf("Update() = %v", err)
		}
		if got := strings.Contains(logs.String(), "status="+step.status); got != step.warned {
			t.Fatalf("step %d: warned = %v, want %v:\n%s", i, got, step.warned, logs)
		}
	}
	if len(g.warned) != 0 {
		t.Fatalf("warned = %v, want empty once the instance is gone", g.warned)
	}
}

func TestIncreaseRequest(t *testing.T) {
	fake := &fakeCompute{images: map[string]string{"standard-images/ubuntu-2404-lts": "image-latest"}}

	g := validGroup()
	g.ImageID = ""
	g.ImageFamily = "ubuntu-2404-lts"
	g.MemoryGB = 0.5
	g.NAT = true
	g.Preemptible = true
	g.Labels = map[string]string{"env": "ci"}
	g.Metadata = map[string]string{"serial-port-enable": "1"}
	g.UserData = "#cloud-config\n"
	initGroup(t, g, fake, provider.Settings{})

	succeeded, err := g.Increase(context.Background(), 3)
	if err != nil || succeeded != 3 {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}
	if fake.imageLookups != 1 {
		t.Fatalf("image lookups = %d, want one per Increase", fake.imageLookups)
	}

	req := fake.created[0]

	if !strings.HasPrefix(req.Name, "runner-") || len(req.Name) != len("runner-")+8 {
		t.Fatalf("instance name = %q", req.Name)
	}
	if req.ImageID != "image-latest" {
		t.Fatalf("ImageID = %q, want the one resolved from the family", req.ImageID)
	}
	if req.MemoryBytes != 512<<20 || req.DiskSizeBytes != 30<<30 {
		t.Fatalf("MemoryBytes = %d, DiskSizeBytes = %d", req.MemoryBytes, req.DiskSizeBytes)
	}
	if req.PlatformID != defaultPlatformID || req.DiskType != defaultDiskType || req.CoreFraction != 100 {
		t.Fatalf("defaults not applied: %+v", req)
	}
	if !req.NAT || !req.Preemptible {
		t.Fatalf("NAT = %v, Preemptible = %v", req.NAT, req.Preemptible)
	}

	wantLabels := map[string]string{"env": "ci", labelGroup: "runner", labelManagedBy: NAME}
	for k, v := range wantLabels {
		if req.Labels[k] != v {
			t.Fatalf("label %s = %q, want %q", k, req.Labels[k], v)
		}
	}

	if req.Metadata["serial-port-enable"] != "1" || req.Metadata[metadataUserData] != "#cloud-config\n" {
		t.Fatalf("metadata = %v", req.Metadata)
	}
	if !strings.HasPrefix(req.Metadata[metadataSSHKeys], "ubuntu:ssh-ed25519 ") {
		t.Fatalf("metadata ssh-keys = %q", req.Metadata[metadataSSHKeys])
	}
	if len(g.settings.Key) == 0 {
		t.Fatal("generated private key was not stored in connector settings")
	}
	if _, ok := g.Labels[labelGroup]; ok {
		t.Fatal("instanceLabels() modified the configured labels")
	}
}

func TestIncreaseWinRMHasNoSSHKey(t *testing.T) {
	fake := &fakeCompute{}
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{ConnectorConfig: provider.ConnectorConfig{
		Protocol:             provider.ProtocolWinRM,
		Password:             "secret",
		UseStaticCredentials: true,
	}})

	if _, err := g.Increase(context.Background(), 1); err != nil {
		t.Fatalf("Increase() = %v", err)
	}
	if _, ok := fake.created[0].Metadata[metadataSSHKeys]; ok {
		t.Fatal("ssh-keys metadata set for a winrm group")
	}
	if g.settings.Username != "Administrator" {
		t.Fatalf("Username = %q", g.settings.Username)
	}
}

func TestIncreasePlacementFallback(t *testing.T) {
	fake := &fakeCompute{create: func(req yandexapi.CreateInstanceRequest) error {
		if req.Zone == "ru-central1-a" {
			return errors.New("zone is full")
		}
		return nil
	}}

	g := validGroup()
	g.Zone, g.SubnetID = "", ""
	g.Placements = []Placement{
		{Zone: "ru-central1-a", SubnetID: "subnet-a"},
		{Zone: "ru-central1-b", SubnetID: "subnet-b", PlatformID: "standard-v2"},
	}
	initGroup(t, g, fake, provider.Settings{})

	succeeded, err := g.Increase(context.Background(), 1)
	if err != nil || succeeded != 1 {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}
	if len(fake.created) != 2 {
		t.Fatalf("create attempts = %d, want 2", len(fake.created))
	}

	second := fake.created[1]
	if second.Zone != "ru-central1-b" || second.SubnetID != "subnet-b" || second.PlatformID != "standard-v2" {
		t.Fatalf("second attempt = %+v", second)
	}
	if fake.created[0].Name == second.Name {
		t.Fatal("instance name reused across attempts")
	}
}

// Ошибка, которая есть во всех размещениях (права, образ), перепробуется везде
// и вернётся раннеру со всеми зонами.
func TestIncreaseErrorInAllPlacements(t *testing.T) {
	fake := &fakeCompute{create: func(yandexapi.CreateInstanceRequest) error {
		return errors.New("permission denied")
	}}

	g := validGroup()
	g.Zone, g.SubnetID = "", ""
	g.Placements = []Placement{
		{Zone: "ru-central1-a", SubnetID: "subnet-a"},
		{Zone: "ru-central1-b", SubnetID: "subnet-b"},
	}
	initGroup(t, g, fake, provider.Settings{})

	succeeded, err := g.Increase(context.Background(), 1)
	if err == nil || succeeded != 0 {
		t.Fatalf("Increase() = %d, %v, want an error", succeeded, err)
	}
	if len(fake.created) != 2 {
		t.Fatalf("create attempts = %d, want 2", len(fake.created))
	}
	for _, zone := range []string{"ru-central1-a", "ru-central1-b"} {
		if !strings.Contains(err.Error(), zone) {
			t.Fatalf("error %q does not mention %s", err, zone)
		}
	}
}

// Закрытая зона отвечает FailedPrecondition "Zone is down" — тоже повод идти дальше.
func TestIncreaseFallbackOnZoneDown(t *testing.T) {
	fake := &fakeCompute{create: func(req yandexapi.CreateInstanceRequest) error {
		if req.Zone == "ru-central1-a" {
			return errors.New("rpc error: code = FailedPrecondition desc = Zone is down")
		}
		return nil
	}}
	g := asyncPlacementsGroup()
	initGroup(t, g, fake, provider.Settings{})

	if succeeded, err := g.Increase(context.Background(), 1); err != nil || succeeded != 1 {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}
	if got := fake.created[len(fake.created)-1].Zone; got != "ru-central1-b" {
		t.Fatalf("instance went to %s, want ru-central1-b", got)
	}
	// отказавшая зона в конце очереди: следующий запрос сразу во вторую
	if succeeded, err := g.Increase(context.Background(), 1); err != nil || succeeded != 1 {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}
	if n := len(fake.created); n != 3 || fake.created[2].Zone != "ru-central1-b" {
		t.Fatalf("attempts = %+v, want the second request to go straight to ru-central1-b", fake.created)
	}
}

// failEverySecond — облако принимает запросы через один.
func failEverySecond() func(yandexapi.CreateInstanceRequest) error {
	var calls int
	// вызывается под мьютексом фейка
	return func(yandexapi.CreateInstanceRequest) error {
		calls++
		if calls%2 == 0 {
			return errors.New("quota")
		}
		return nil
	}
}

func TestIncreasePartialSuccess(t *testing.T) {
	fake := &fakeCompute{create: failEverySecond()}
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})
	logs := captureLogs(g)

	succeeded, err := g.Increase(context.Background(), 8)
	if err != nil || succeeded != 4 {
		t.Fatalf("Increase() = %d, %v, want 4 and no error", succeeded, err)
	}
	g.watchers.Wait()
	if !strings.Contains(logs.String(), "quota") {
		t.Fatalf("the refusals are not in the log:\n%s", logs)
	}
}

func TestIncreaseImageFamilyNotFound(t *testing.T) {
	fake := &fakeCompute{}
	g := validGroup()
	g.ImageID = ""
	g.ImageFamily = "no-such-family"
	initGroup(t, g, fake, provider.Settings{})

	succeeded, err := g.Increase(context.Background(), 1)
	if succeeded != 0 || !errors.Is(err, yandexapi.ErrNotFound) {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}
	if len(fake.created) != 0 {
		t.Fatal("instance creation attempted without an image")
	}
	if g.failures != 1 {
		t.Fatalf("failures = %d, want the failed lookup to back off", g.failures)
	}
}

func TestDecrease(t *testing.T) {
	fake := &fakeCompute{deleteErr: map[string]error{
		"gone":   fmt.Errorf("%w: instance gone", yandexapi.ErrNotFound),
		"broken": errors.New("internal error"),
	}}
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})

	logs := captureLogs(g)

	deleted, err := g.Decrease(context.Background(), []string{"ok", "gone", "broken"})
	if err != nil {
		t.Fatalf("Decrease() = %v, want the error only in the log", err)
	}
	if !strings.Contains(logs.String(), "could not delete instance broken: internal error") {
		t.Fatalf("the failed deletion is not in the log:\n%s", logs)
	}
	if !slices.Equal(deleted, []string{"ok", "gone"}) {
		t.Fatalf("Decrease() deleted = %v", deleted)
	}

	if deleted, err := g.Decrease(context.Background(), []string{"broken"}); err == nil || len(deleted) != 0 {
		t.Fatalf("Decrease() = %v, %v, want an error when nothing was deleted", deleted, err)
	}
}

func TestConnectInfo(t *testing.T) {
	fake := &fakeCompute{instances: []yandexapi.Instance{
		{ID: "a", InternalIP: "10.0.0.5", ExternalIP: "203.0.113.7"},
	}}
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})

	info, err := g.ConnectInfo(context.Background(), "a")
	if err != nil {
		t.Fatalf("ConnectInfo() = %v", err)
	}
	if info.ID != "a" || info.InternalAddr != "10.0.0.5" || info.ExternalAddr != "203.0.113.7" {
		t.Fatalf("ConnectInfo() = %+v", info)
	}
	if info.Username != "ubuntu" || len(info.Key) == 0 {
		t.Fatalf("ConnectInfo() credentials: username=%q has_key=%v", info.Username, len(info.Key) > 0)
	}

	if _, err := g.ConnectInfo(context.Background(), "missing"); !errors.Is(err, yandexapi.ErrNotFound) {
		t.Fatalf("ConnectInfo(missing) = %v", err)
	}
}

func TestStaticSSHKey(t *testing.T) {
	pub, priv, err := generateSSHKeyPair()
	if err != nil {
		t.Fatal(err)
	}

	g := validGroup()
	initGroup(t, g, &fakeCompute{}, provider.Settings{ConnectorConfig: provider.ConnectorConfig{
		Username:             "ci",
		Key:                  priv,
		UseStaticCredentials: true,
	}})

	if want := "ci:" + strings.TrimSpace(string(pub)); g.sshKeysMetadata != want {
		t.Fatalf("ssh-keys = %q, want %q", g.sshKeysMetadata, want)
	}
}

func TestShutdownClosesClient(t *testing.T) {
	fake := &fakeCompute{}
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})

	if err := g.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() = %v", err)
	}
	if !fake.closed {
		t.Fatal("client was not closed")
	}
}

// Принятое после остановки не отслеживается, а watchers.Add не гоняется с Wait.
func TestShutdownDuringIncrease(t *testing.T) {
	fake := &fakeCompute{}
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})
	_ = g.Shutdown(context.Background())
	if succeeded, err := g.Increase(context.Background(), 1); err != nil || succeeded != 1 {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}
	g.watchers.Wait()
	if n := fake.waits.Load(); n != 0 {
		t.Fatalf("operations watched after Shutdown = %d, want 0", n)
	}

	for range 200 {
		g := validGroup()
		initGroup(t, g, &fakeCompute{}, provider.Settings{})

		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = g.Increase(context.Background(), 20)
		}()
		_ = g.Shutdown(context.Background())
		<-done
	}
}

func TestInitErrors(t *testing.T) {
	orig := newCompute
	t.Cleanup(func() { newCompute = orig })

	var built bool
	newCompute = func(context.Context, string) (yandexapi.Compute, error) {
		built = true
		return &fakeCompute{}, nil
	}

	t.Run("invalid config", func(t *testing.T) {
		g := validGroup()
		g.FolderID = ""
		if _, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{}); err == nil {
			t.Fatal("Init() = nil for an invalid config")
		}
		if built {
			t.Fatal("api client built although the config is invalid")
		}
	})

	t.Run("unreadable user data file", func(t *testing.T) {
		g := validGroup()
		g.UserDataFile = "/nonexistent/user-data.yml"
		if _, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{}); err == nil {
			t.Fatal("Init() = nil for a missing user_data_file")
		}
	})

	t.Run("invalid static ssh key", func(t *testing.T) {
		g := validGroup()
		settings := provider.Settings{ConnectorConfig: provider.ConnectorConfig{
			Key:                  []byte("not a key"),
			UseStaticCredentials: true,
		}}
		if _, err := g.Init(context.Background(), hclog.NewNullLogger(), settings); err == nil {
			t.Fatal("Init() = nil for an invalid static ssh key")
		}
	})

	t.Run("client cannot be built", func(t *testing.T) {
		newCompute = func(_ context.Context, keyFile string) (yandexapi.Compute, error) {
			return nil, fmt.Errorf("could not load service account key %s", keyFile)
		}

		g := validGroup()
		g.ServiceAccountKeyFile = "/etc/gitlab-runner/yc-key.json"
		_, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{})
		if err == nil || !strings.Contains(err.Error(), "/etc/gitlab-runner/yc-key.json") {
			t.Fatalf("Init() = %v, want the key file error", err)
		}
	})
}

// Статический пароль по SSH: ключа нет, в metadata класть нечего.
func TestStaticSSHPasswordHasNoKey(t *testing.T) {
	fake := &fakeCompute{}
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{ConnectorConfig: provider.ConnectorConfig{
		Password:             "secret",
		UseStaticCredentials: true,
	}})

	if _, err := g.Increase(context.Background(), 1); err != nil {
		t.Fatalf("Increase() = %v", err)
	}
	if _, ok := fake.created[0].Metadata[metadataSSHKeys]; ok {
		t.Fatal("ssh-keys metadata set without a key")
	}
	if len(g.settings.Key) != 0 {
		t.Fatal("a key was generated despite use_static_credentials")
	}
}

func TestUpdateListError(t *testing.T) {
	fake := &fakeCompute{listErr: errors.New("unavailable")}
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})

	called := false
	err := g.Update(context.Background(), func(string, provider.State) { called = true })
	if err == nil || called {
		t.Fatalf("Update() = %v, callback called = %v", err, called)
	}
}

func TestDecreaseEmpty(t *testing.T) {
	g := validGroup()
	initGroup(t, g, &fakeCompute{}, provider.Settings{})

	deleted, err := g.Decrease(context.Background(), nil)
	if err != nil || len(deleted) != 0 {
		t.Fatalf("Decrease(nil) = %v, %v", deleted, err)
	}
}

func TestHeartbeatAndSuspendResume(t *testing.T) {
	g := validGroup()
	initGroup(t, g, &fakeCompute{}, provider.Settings{})

	if err := g.Heartbeat(context.Background(), "a"); err != nil {
		t.Fatalf("Heartbeat() = %v", err)
	}
	if _, err := g.Suspend(context.Background(), []string{"a"}); !errors.Is(err, provider.ErrSuspendResumeNotSupported) {
		t.Fatalf("Suspend() = %v", err)
	}
	if _, err := g.Resume(context.Background(), []string{"a"}); !errors.Is(err, provider.ErrSuspendResumeNotSupported) {
		t.Fatalf("Resume() = %v", err)
	}
}

// Shutdown зовут и после неудачного Init, когда клиента ещё нет.
func TestShutdownWithoutInit(t *testing.T) {
	if err := validGroup().Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() = %v", err)
	}
}

func TestRandomSuffix(t *testing.T) {
	a, b := randomSuffix(), randomSuffix()
	if len(a) != 8 || a == b {
		t.Fatalf("randomSuffix() = %q, %q", a, b)
	}
}

// Цикл раннера однопоточный: пока Increase не вернулся, не идут ни Update, ни
// удаление. Поэтому он обязан вернуться, не дожидаясь операций.
func TestIncreaseDoesNotWaitForOperations(t *testing.T) {
	fake := &fakeCompute{hold: make(chan struct{})}
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})

	type result struct {
		succeeded int
		err       error
	}
	done := make(chan result, 1)
	go func() {
		succeeded, err := g.Increase(context.Background(), 3)
		done <- result{succeeded, err}
	}()

	select {
	case r := <-done:
		if r.err != nil || r.succeeded != 3 {
			t.Fatalf("Increase() = %d, %v", r.succeeded, r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Increase() is blocked on unfinished create operations")
	}

	// принятые инстансы уже видны раннеру как creating
	creating := 0
	if err := g.Update(context.Background(), func(_ string, state provider.State) {
		if state == provider.StateCreating {
			creating++
		}
	}); err != nil || creating != 3 {
		t.Fatalf("Update() reported %d creating instances, err %v, want 3", creating, err)
	}

	close(fake.hold)
	g.watchers.Wait()
}

func asyncPlacementsGroup() *InstanceGroup {
	g := validGroup()
	g.Zone, g.SubnetID = "", ""
	g.Placements = []Placement{
		{Zone: "ru-central1-a", SubnetID: "subnet-a"},
		{Zone: "ru-central1-b", SubnetID: "subnet-b"},
	}
	return g
}

// Нехватка ресурсов зоны приходит уже после того, как запрос принят. Increase
// к этому моменту вернулся, поэтому fallback срабатывает на следующем запросе:
// размещение уходит в конец очереди, а через placementCooldown возвращается.
func TestAsyncExhaustionMovesPlacementToTheEnd(t *testing.T) {
	exhausted := true
	fake := &fakeCompute{}
	fake.opErr = func(req yandexapi.CreateInstanceRequest) error {
		if exhausted && req.Zone == "ru-central1-a" {
			return errors.New("not enough resources in zone")
		}
		return nil
	}

	now := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	g := asyncPlacementsGroup()
	g.now = func() time.Time { return now }
	initGroup(t, g, fake, provider.Settings{})

	increase := func() string {
		t.Helper()
		succeeded, err := g.Increase(context.Background(), 1)
		if err != nil || succeeded != 1 {
			t.Fatalf("Increase() = %d, %v", succeeded, err)
		}
		g.watchers.Wait()
		return fake.created[len(fake.created)-1].Zone
	}

	if zone := increase(); zone != "ru-central1-a" {
		t.Fatalf("first request went to %s, want the first placement", zone)
	}
	if zone := increase(); zone != "ru-central1-b" {
		t.Fatalf("request after the async failure went to %s, want the next placement", zone)
	}

	exhausted = false
	now = now.Add(placementCooldown - time.Second)
	if zone := increase(); zone != "ru-central1-b" {
		t.Fatalf("request within the cooldown went to %s", zone)
	}

	now = now.Add(2 * time.Second)
	if zone := increase(); zone != "ru-central1-a" {
		t.Fatalf("request after the cooldown went to %s, want the first placement again", zone)
	}
}

// Размещения в конце очереди не выключены: если ресурсы кончились везде,
// пробуем все в порядке из конфига, а не отказываем раннеру без попытки.
func TestAllPlacementsExhaustedAreStillTried(t *testing.T) {
	fake := &fakeCompute{opErr: func(yandexapi.CreateInstanceRequest) error {
		return errors.New("not enough resources")
	}}
	g := asyncPlacementsGroup()
	initGroup(t, g, fake, provider.Settings{})

	var zones []string
	for range 3 {
		if succeeded, err := g.Increase(context.Background(), 1); err != nil || succeeded != 1 {
			t.Fatalf("Increase() = %d, %v", succeeded, err)
		}
		g.watchers.Wait()
		skipBackoff(g)
		zones = append(zones, fake.created[len(fake.created)-1].Zone)
	}

	want := []string{"ru-central1-a", "ru-central1-b", "ru-central1-a"}
	if strings.Join(zones, ",") != strings.Join(want, ",") {
		t.Fatalf("zones tried = %v, want %v", zones, want)
	}
}

func threeZoneGroup(strategy string) *InstanceGroup {
	g := validGroup()
	g.Zone, g.SubnetID = "", ""
	g.Placements = []Placement{
		{Zone: "ru-central1-a", SubnetID: "subnet-a"},
		{Zone: "ru-central1-b", SubnetID: "subnet-b"},
		{Zone: "ru-central1-d", SubnetID: "subnet-d"},
	}
	g.PlacementStrategy = strategy
	return g
}

// round_robin раскладывает инстансы по зонам по очереди.
func TestRoundRobinSpreadsAcrossZones(t *testing.T) {
	fake := &fakeCompute{}
	g := threeZoneGroup(strategyRoundRobin)
	initGroup(t, g, fake, provider.Settings{})

	if succeeded, err := g.Increase(context.Background(), 6); err != nil || succeeded != 6 {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}

	perZone := map[string]int{}
	for _, req := range fake.created {
		perZone[req.Zone]++
	}
	for _, zone := range []string{"ru-central1-a", "ru-central1-b", "ru-central1-d"} {
		if perZone[zone] != 2 {
			t.Fatalf("instances per zone = %v, want 2 in each", perZone)
		}
	}
}

// Отказавшая зона уходит в конец, round_robin крутится по живым, а запрос,
// попавший на мёртвую зону, сразу уходит в следующую.
func TestRoundRobinSkipsFailedZone(t *testing.T) {
	fake := &fakeCompute{create: func(req yandexapi.CreateInstanceRequest) error {
		if req.Zone == "ru-central1-b" {
			return errors.New("zone is down")
		}
		return nil
	}}
	g := threeZoneGroup(strategyRoundRobin)
	initGroup(t, g, fake, provider.Settings{})

	var zones []string
	for range 4 {
		if succeeded, err := g.Increase(context.Background(), 1); err != nil || succeeded != 1 {
			t.Fatalf("Increase() = %d, %v", succeeded, err)
		}
		zones = append(zones, fake.created[len(fake.created)-1].Zone)
	}

	want := []string{"ru-central1-a", "ru-central1-d", "ru-central1-d", "ru-central1-a"}
	if strings.Join(zones, ",") != strings.Join(want, ",") {
		t.Fatalf("zones = %v, want %v", zones, want)
	}
}

// random начинает с любой зоны, фолбэк всё равно обходит все.
func TestRandomCoversAllZones(t *testing.T) {
	fake := &fakeCompute{}
	g := threeZoneGroup(strategyRandom)
	initGroup(t, g, fake, provider.Settings{})

	seen := map[string]bool{}
	for range 200 {
		order := g.orderedPlacements()
		if len(order) != 3 {
			t.Fatalf("placements = %v, want all 3", order)
		}
		seen[order[0].Zone] = true
	}
	if len(seen) != 3 {
		t.Fatalf("first placements seen = %v, want all 3 zones", seen)
	}
}

// Остановка плагина не должна висеть на операциях, которые ещё идут.
func TestShutdownDoesNotWaitForOperations(t *testing.T) {
	fake := &fakeCompute{hold: make(chan struct{})}
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})

	if succeeded, err := g.Increase(context.Background(), 2); err != nil || succeeded != 2 {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}

	done := make(chan error, 1)
	go func() { done <- g.Shutdown(context.Background()) }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Shutdown() = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown() is blocked on unfinished create operations")
	}

	// отменённое ожидание — не отказ зоны
	if got := g.orderedPlacements(); len(got) != 1 || len(g.exhaustedUntil) != 0 {
		t.Fatalf("placements after shutdown = %v, exhausted = %v", got, g.exhaustedUntil)
	}
}

// skipBackoff — для тестов порядка размещений, где пауза после отказа мешает.
func skipBackoff(g *InstanceGroup) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.failures = 0
	g.retryAt = time.Time{}
	g.probeUntil = time.Time{}
}

// Отказали все размещения — до конца паузы в облако не ходим, после неё
// шлём один пробный инстанс, а не всю пачку.
func TestBackoffAfterAllPlacementsFail(t *testing.T) {
	fake := &fakeCompute{}
	fake.create = func(yandexapi.CreateInstanceRequest) error {
		return errors.New("quota exceeded")
	}

	now := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	g := asyncPlacementsGroup()
	g.now = func() time.Time { return now }
	initGroup(t, g, fake, provider.Settings{})

	if succeeded, err := g.Increase(context.Background(), 5); succeeded != 0 || err == nil {
		t.Fatalf("Increase() = %d, %v, want an error", succeeded, err)
	}
	attempts := len(fake.created)

	now = now.Add(backoffMin - time.Second)
	succeeded, err := g.Increase(context.Background(), 5)
	if succeeded != 0 || err == nil || !strings.Contains(err.Error(), "quota exceeded") {
		t.Fatalf("Increase() during backoff = %d, %v, want the last error", succeeded, err)
	}
	if len(fake.created) != attempts {
		t.Fatalf("create attempts during backoff = %d, want none", len(fake.created)-attempts)
	}

	now = now.Add(2 * time.Second)
	if succeeded, err := g.Increase(context.Background(), 5); succeeded != 0 || err == nil {
		t.Fatalf("Increase() = %d, %v, want an error", succeeded, err)
	}
	// один инстанс по всем размещениям
	if got := len(fake.created) - attempts; got != len(g.placements) {
		t.Fatalf("create attempts after backoff = %d, want %d", got, len(g.placements))
	}
}

// Пауза удваивается с каждым отказом и упирается в backoffMax.
func TestBackoffGrowsAndIsCapped(t *testing.T) {
	fake := &fakeCompute{}
	fake.create = func(yandexapi.CreateInstanceRequest) error {
		return errors.New("forbidden")
	}

	now := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	g := validGroup()
	g.now = func() time.Time { return now }
	initGroup(t, g, fake, provider.Settings{})

	var delays []time.Duration
	for range 8 {
		if succeeded, err := g.Increase(context.Background(), 1); succeeded != 0 || err == nil {
			t.Fatalf("Increase() = %d, %v, want an error", succeeded, err)
		}
		delays = append(delays, g.retryAt.Sub(now))
		now = g.retryAt
	}

	want := []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second,
		160 * time.Second, backoffMax, backoffMax, backoffMax}
	if !slices.Equal(delays, want) {
		t.Fatalf("delays = %v, want %v", delays, want)
	}
}

// Пачка инстансов, разом упавших в операции, — один отказ, а не N.
func TestBackoffCountsAsyncBatchOnce(t *testing.T) {
	fake := &fakeCompute{}
	fake.hold = make(chan struct{})
	fake.opErr = func(yandexapi.CreateInstanceRequest) error {
		return errors.New("not enough resources in zone")
	}

	now := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	g := validGroup()
	g.now = func() time.Time { return now }
	initGroup(t, g, fake, provider.Settings{})

	if succeeded, err := g.Increase(context.Background(), 5); err != nil || succeeded != 5 {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}
	close(fake.hold)
	g.watchers.Wait()

	if g.failures != 1 || !g.retryAt.Equal(now.Add(backoffMin)) {
		t.Fatalf("failures = %d, retry in %s, want 1 and %s", g.failures, g.retryAt.Sub(now), backoffMin)
	}

	// облако откатило ВМ: квоту это не освобождает, пауза продолжается
	fake.instances = nil
	updateStates(t, g)
	if succeeded, err := g.Increase(context.Background(), 1); succeeded != 0 || err == nil {
		t.Fatalf("Increase() = %d, %v, want backoff", succeeded, err)
	}
}

// Пока пробный инстанс создаётся, новых не просим; поднялся — снова полная
// скорость.
func TestBackoffProbeAndReset(t *testing.T) {
	fail := true
	fake := &fakeCompute{}
	fake.create = func(yandexapi.CreateInstanceRequest) error {
		if fail {
			return errors.New("quota exceeded")
		}
		return nil
	}

	now := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	g := validGroup()
	g.now = func() time.Time { return now }
	initGroup(t, g, fake, provider.Settings{})

	if succeeded, _ := g.Increase(context.Background(), 3); succeeded != 0 {
		t.Fatalf("Increase() = %d, want 0", succeeded)
	}

	fail = false
	fake.hold = make(chan struct{})
	now = now.Add(backoffMin)
	if succeeded, err := g.Increase(context.Background(), 3); err != nil || succeeded != 1 {
		t.Fatalf("probe Increase() = %d, %v, want 1", succeeded, err)
	}
	if succeeded, err := g.Increase(context.Background(), 3); err != nil || succeeded != 0 {
		t.Fatalf("Increase() while probing = %d, %v, want 0 and no error", succeeded, err)
	}

	close(fake.hold)
	g.watchers.Wait()

	before := len(fake.created)
	if succeeded, err := g.Increase(context.Background(), 3); err != nil || succeeded != 3 {
		t.Fatalf("Increase() after the probe came up = %d, %v, want 3", succeeded, err)
	}
	if got := len(fake.created) - before; got != 3 {
		t.Fatalf("create attempts = %d, want 3", got)
	}
}

// Застрявший пробный инстанс не держит группу вечно: через backoffMax — новый.
func TestBackoffProbeTimeout(t *testing.T) {
	fail := true
	fake := &fakeCompute{}
	fake.hold = make(chan struct{})
	defer close(fake.hold)
	fake.create = func(yandexapi.CreateInstanceRequest) error {
		if fail {
			return errors.New("forbidden")
		}
		return nil
	}

	now := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	g := validGroup()
	g.now = func() time.Time { return now }
	initGroup(t, g, fake, provider.Settings{})

	_, _ = g.Increase(context.Background(), 1)
	fail = false
	now = now.Add(backoffMin)
	if succeeded, _ := g.Increase(context.Background(), 1); succeeded != 1 {
		t.Fatalf("probe Increase() = %d, want 1", succeeded)
	}

	now = now.Add(backoffMax - time.Second)
	if succeeded, _ := g.Increase(context.Background(), 1); succeeded != 0 {
		t.Fatalf("Increase() while probing = %d, want 0", succeeded)
	}
	now = now.Add(time.Second)
	if succeeded, _ := g.Increase(context.Background(), 1); succeeded != 1 {
		t.Fatalf("Increase() after the probe timeout = %d, want a new probe", succeeded)
	}
}

// Упала одна зона из двух — остальные здоровы, паузы нет: следующий запрос
// сразу идёт в соседнюю.
func TestBackoffNotOnOneFailedZone(t *testing.T) {
	fake := &fakeCompute{
		hold: make(chan struct{}), // чтобы вся пачка ушла в первую зону
		opErr: func(req yandexapi.CreateInstanceRequest) error {
			if req.Zone == "ru-central1-a" {
				return errors.New("not enough resources in zone")
			}
			return nil
		},
	}
	g := asyncPlacementsGroup()
	initGroup(t, g, fake, provider.Settings{})

	if succeeded, err := g.Increase(context.Background(), 3); err != nil || succeeded != 3 {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}
	close(fake.hold)
	g.watchers.Wait()

	if succeeded, err := g.Increase(context.Background(), 3); err != nil || succeeded != 3 {
		t.Fatalf("Increase() after one zone failed = %d, %v, want 3", succeeded, err)
	}
	for _, req := range fake.created[3:] {
		if req.Zone != "ru-central1-b" {
			t.Fatalf("instance went to %s, want ru-central1-b", req.Zone)
		}
	}
}

// Упали операции во всех зонах — пауза, и пачка по-прежнему один отказ.
func TestBackoffWhenEveryZoneFailsAsync(t *testing.T) {
	fake := &fakeCompute{
		hold:  make(chan struct{}),
		opErr: func(yandexapi.CreateInstanceRequest) error { return errors.New("not enough resources in zone") },
	}
	g := threeZoneGroup(strategyRoundRobin)
	initGroup(t, g, fake, provider.Settings{})

	if succeeded, err := g.Increase(context.Background(), 6); err != nil || succeeded != 6 {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}
	close(fake.hold)
	g.watchers.Wait()

	if g.failures != 1 {
		t.Fatalf("failures = %d, want 1", g.failures)
	}
	if succeeded, err := g.Increase(context.Background(), 1); succeeded != 0 || err == nil {
		t.Fatalf("Increase() = %d, %v, want backoff", succeeded, err)
	}
}

// Пробный инстанс упал, но есть здоровая зона: следующая проба — сразу туда.
func TestBackoffFailedProbeMovesToNextPlacement(t *testing.T) {
	fake := &fakeCompute{create: func(yandexapi.CreateInstanceRequest) error { return errors.New("quota exceeded") }}
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	g := asyncPlacementsGroup()
	g.now = func() time.Time { return now }
	initGroup(t, g, fake, provider.Settings{})

	_, _ = g.Increase(context.Background(), 1)
	now = now.Add(placementCooldown) // обе зоны снова в строю, но бэкоф ещё не снят

	fake.create = nil
	fake.opErr = func(yandexapi.CreateInstanceRequest) error { return errors.New("zone is down") }
	for _, zone := range []string{"ru-central1-a", "ru-central1-b"} {
		if succeeded, err := g.Increase(context.Background(), 3); err != nil || succeeded != 1 {
			t.Fatalf("probe Increase() = %d, %v, want 1", succeeded, err)
		}
		g.watchers.Wait()
		if got := fake.created[len(fake.created)-1].Zone; got != zone {
			t.Fatalf("probe went to %s, want %s", got, zone)
		}
	}

	if g.failures != 2 {
		t.Fatalf("failures = %d, want 2: the pause resumes once every zone has failed", g.failures)
	}
}

// Удалённая нами ВМ освободила квоту: пауза кончается, когда ВМ пропала из
// списка, но следующий запрос — всё ещё один пробный.
func TestBackoffEndsWhenDeletedInstanceIsGone(t *testing.T) {
	labels := map[string]string{labelGroup: "runner"}
	running := yandexapi.Instance{ID: "a", Status: yandexapi.StatusRunning, Labels: labels}
	stopped := yandexapi.Instance{ID: "a", Status: yandexapi.StatusStopped, Labels: labels}

	tests := []struct {
		name     string
		instance yandexapi.Instance
		decrease bool
		want     int // сколько ВМ запросит Increase, когда она пропадёт
	}{
		{name: "decrease", instance: running, decrease: true, want: 1},
		{name: "broken", instance: stopped, want: 1},
		// ВМ, которую откатило само облако, паузу не снимает
		{name: "rolled back by the cloud", instance: running, want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeCompute{
				instances: []yandexapi.Instance{tt.instance},
				create:    func(yandexapi.CreateInstanceRequest) error { return errors.New("quota exceeded") },
			}
			g := validGroup()
			initGroup(t, g, fake, provider.Settings{})

			if tt.decrease {
				if _, err := g.Decrease(context.Background(), []string{"a"}); err != nil {
					t.Fatalf("Decrease() = %v", err)
				}
			}
			_, _ = g.Increase(context.Background(), 3)

			// удаление только запрошено, квота ещё занята
			updateStates(t, g)
			if succeeded, err := g.Increase(context.Background(), 3); succeeded != 0 || err == nil {
				t.Fatalf("Increase() before the instance is gone = %d, %v, want backoff", succeeded, err)
			}

			fake.instances, fake.create = nil, nil
			fake.hold = make(chan struct{})
			updateStates(t, g)
			if succeeded, _ := g.Increase(context.Background(), 3); succeeded != tt.want {
				t.Fatalf("Increase() after the instance is gone = %d, want %d", succeeded, tt.want)
			}
			if g.failures != 1 || len(g.deleting) != 0 {
				t.Fatalf("failures = %d, deleting = %v, want 1 and empty", g.failures, g.deleting)
			}
		})
	}
}

// ВМ, создание которой упало, может остаться в списке как ERROR. Её удаляет
// Update, но квоту это не освобождает: пауза должна дожить до конца, иначе такие
// ВМ создавались бы без остановки.
func TestDeletedFailedCreateKeepsPause(t *testing.T) {
	fake := &fakeCompute{opErr: func(yandexapi.CreateInstanceRequest) error { return errors.New("internal error") }}
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})

	if succeeded, err := g.Increase(context.Background(), 1); err != nil || succeeded != 1 {
		t.Fatalf("Increase() = %d, %v, want 1", succeeded, err)
	}
	g.watchers.Wait()

	fake.instances[0].Status = yandexapi.StatusError
	updateStates(t, g)
	if len(fake.deleted) != 1 {
		t.Fatalf("deleted = %v, want the failed instance", fake.deleted)
	}
	fake.instances = nil
	updateStates(t, g)

	if succeeded, err := g.Increase(context.Background(), 1); succeeded != 0 || err == nil {
		t.Fatalf("Increase() = %d, %v, want backoff", succeeded, err)
	}
	if len(g.failedCreates) != 0 {
		t.Fatalf("failedCreates = %v, want empty", g.failedCreates)
	}
}

// Освободившаяся квота не добавляет вторую пробную ВМ к той, что создаётся.
func TestDeletedInstanceKeepsProbeInFlight(t *testing.T) {
	fake := &fakeCompute{create: func(yandexapi.CreateInstanceRequest) error { return errors.New("quota exceeded") }}
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	g := validGroup()
	g.now = func() time.Time { return now }
	initGroup(t, g, fake, provider.Settings{})

	_, _ = g.Increase(context.Background(), 1)
	now = now.Add(backoffMin)
	fake.create, fake.hold = nil, make(chan struct{})
	if succeeded, err := g.Increase(context.Background(), 3); err != nil || succeeded != 1 {
		t.Fatalf("probe Increase() = %d, %v, want 1", succeeded, err)
	}

	if _, err := g.Decrease(context.Background(), []string{"never-seen"}); err != nil {
		t.Fatalf("Decrease() = %v", err)
	}
	updateStates(t, g)
	if succeeded, err := g.Increase(context.Background(), 3); err != nil || succeeded != 0 {
		t.Fatalf("Increase() while probing = %d, %v, want 0", succeeded, err)
	}
	if len(g.deleting) != 0 {
		t.Fatalf("deleting = %v, want empty", g.deleting)
	}
}

// На отказ размещения — одна запись, с ошибкой и сроком.
func TestPlacementFailureIsLoggedOnce(t *testing.T) {
	fake := &fakeCompute{create: func(req yandexapi.CreateInstanceRequest) error {
		if req.Zone == "ru-central1-a" {
			return errors.New("zone is down")
		}
		return nil
	}}
	g := asyncPlacementsGroup()
	initGroup(t, g, fake, provider.Settings{})
	logs := captureLogs(g)

	_, _ = g.Increase(context.Background(), 1)
	g.watchers.Wait()

	if n := strings.Count(logs.String(), "[WARN]"); n != 1 {
		t.Fatalf("warnings = %d, want 1:\n%s", n, logs)
	}
	for _, want := range []string{"zone=ru-central1-a", `error="zone is down"`, "cooldown=10m0s"} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("log does not mention %s:\n%s", want, logs)
		}
	}
}

// Частичный успех и отменённый запрос раннера паузу не включают.
func TestBackoffNotOnPartialSuccessOrCancel(t *testing.T) {
	fake := &fakeCompute{create: failEverySecond()}
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})

	if succeeded, _ := g.Increase(context.Background(), 4); succeeded != 2 {
		t.Fatalf("Increase() = %d, want 2", succeeded)
	}
	g.watchers.Wait()
	if g.failures != 0 {
		t.Fatalf("failures after partial success = %d, want 0", g.failures)
	}

	ctx, cancel := context.WithCancel(context.Background())
	fake.create = func(yandexapi.CreateInstanceRequest) error {
		cancel()
		return context.Canceled
	}
	if succeeded, _ := g.Increase(ctx, 1); succeeded != 0 {
		t.Fatalf("Increase() = %d, want 0", succeeded)
	}
	if g.failures != 0 {
		t.Fatalf("failures after a cancelled request = %d, want 0", g.failures)
	}
}
