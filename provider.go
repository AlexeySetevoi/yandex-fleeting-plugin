package yandex

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	mrand "math/rand/v2"
	"path"
	"slices"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	"golang.org/x/sync/errgroup"

	"gitlab.com/gitlab-org/fleeting/fleeting/provider"

	"github.com/AlexeySetevoi/yandex-fleeting-plugin/internal/yandexapi"
)

const (
	// сколько запросов на создание шлём одновременно
	createConcurrency = 5

	// на сколько размещение уходит в конец очереди после отказа
	placementCooldown = 10 * time.Minute

	// как часто Update повторяет удаление сломанной ВМ
	brokenDeleteRetry = time.Minute
)

// Порядок, в котором пробуются размещения для нового инстанса.
const (
	// ordered — всегда с первого из конфига, остальные только как фолбэк
	strategyOrdered = "ordered"
	// round_robin — каждый новый инстанс начинает со следующего размещения
	strategyRoundRobin = "round_robin"
	// random — со случайного
	strategyRandom = "random"
)

// подменяется в тестах
var newCompute = yandexapi.NewSDKCompute

// Placement — один вариант размещения инстанса, см. InstanceGroup.Placements.
type Placement struct {
	Zone       string `json:"zone"`
	SubnetID   string `json:"subnet_id"`
	PlatformID string `json:"platform_id"`
}

type InstanceGroup struct {
	// Name — префикс имён инстансов и значение label fleeting-group, по
	// которому плагин узнаёт свои машины в каталоге.
	Name string `json:"name"`

	FolderID string `json:"folder_id"`

	// ServiceAccountKeyFile — путь к authorized key (JSON) сервисного
	// аккаунта, можно задать и через YC_SERVICE_ACCOUNT_KEY_FILE. Если не
	// задан — берётся сервисный аккаунт VM, на которой запущен плагин.
	ServiceAccountKeyFile string `json:"service_account_key_file"`

	Zone       string `json:"zone"`
	SubnetID   string `json:"subnet_id"`
	PlatformID string `json:"platform_id"`

	// Placements — упорядоченный список вариантов размещения: если в зоне
	// или на платформе не хватило ресурсов, пробуем следующий. Подсеть
	// привязана к зоне, поэтому задаётся в каждом варианте. Взаимоисключающе
	// с Zone/SubnetID/PlatformID.
	Placements []Placement `json:"placements"`

	// PlacementStrategy — с какого размещения начинать: ordered (по
	// умолчанию), round_robin или random. Фолбэк при отказе идёт по всем
	// остальным размещениям по кругу.
	PlacementStrategy string `json:"placement_strategy"`

	Cores        int     `json:"cores"`
	MemoryGB     float64 `json:"memory_gb"`
	CoreFraction int     `json:"core_fraction"`
	GPUs         int     `json:"gpus"`

	// ImageID и ImageFamily взаимоисключающие. Семейство ищется в
	// ImageFolderID (по умолчанию standard-images) при каждом Increase, так
	// что новые сборки образа подхватываются без правки конфига.
	ImageID       string `json:"image_id"`
	ImageFamily   string `json:"image_family"`
	ImageFolderID string `json:"image_folder_id"`

	DiskType   string `json:"disk_type"`
	DiskSizeGB int    `json:"disk_size_gb"`

	// NAT выдаёт инстансу публичный адрес. Адрес эфемерный и освобождается
	// вместе с машиной.
	NAT              bool     `json:"nat"`
	SecurityGroupIDs []string `json:"security_group_ids"`

	// ServiceAccountID привязывается к создаваемым инстансам.
	ServiceAccountID string `json:"service_account_id"`
	Preemptible      bool   `json:"preemptible"`

	Labels   map[string]string `json:"labels"`
	Metadata map[string]string `json:"metadata"`

	// UserData и UserDataFile взаимоисключающие: cloud-init для Linux,
	// "#ps1"-скрипт для Windows.
	UserData     string `json:"user_data"`
	UserDataFile string `json:"user_data_file"`

	log      hclog.Logger
	settings provider.Settings
	client   yandexapi.Compute

	placements      []Placement
	sshKeysMetadata string

	// За принятыми запросами на создание следят фоновые горутины: Increase
	// их не ждёт, иначе встаёт весь цикл раннера (он однопоточный). Отмена
	// watchCtx и watchers.Add — под mu: после Shutdown новых горутин нет.
	watchCtx    context.Context
	watchCancel context.CancelFunc
	watchers    sync.WaitGroup

	now            func() time.Time
	mu             sync.Mutex
	exhaustedUntil map[Placement]time.Time
	// следующее стартовое размещение для round_robin
	nextPlacement int

	// accepted — id принятых ВМ, которых Update ещё не видел в списке
	accepted map[string]struct{}

	// deleting — ВМ, удаление которых мы запросили, и когда Update последний
	// раз удалял такую как сломанную (ноль — удалял только Decrease); warned —
	// последний залогированный незнакомый статус; ключ — id инстанса
	deleting map[string]time.Time
	warned   map[string]string

	// failedCreates — ВМ, создание которых упало: их удаление паузу не снимает
	failedCreates map[string]struct{}

	// Бэкоф: fleeting повторяет Increase каждые 2 с без паузы, и без неё
	// каждая попытка — инстанс и диск, которые тут же откатываются.
	// failures — отказы подряд, до retryAt в облако не ходим; пока не истёк
	// probeUntil, ждём исхода пробного инстанса; lastErr — для ответа раннеру.
	failures   int
	retryAt    time.Time
	probeUntil time.Time
	lastErr    error
}

var _ provider.InstanceGroup = (*InstanceGroup)(nil)

func (g *InstanceGroup) Init(ctx context.Context, log hclog.Logger, settings provider.Settings) (provider.ProviderInfo, error) {
	g.settings = settings
	g.log = log.With("folder_id", g.FolderID, "name", g.Name)

	g.setConnectorDefaults()
	if err := g.validate(); err != nil {
		return provider.ProviderInfo{}, err
	}
	if err := g.populate(); err != nil {
		return provider.ProviderInfo{}, err
	}

	if g.ServiceAccountKeyFile == "" {
		g.log.Info("service_account_key_file is not set, using the service account of the host instance")
	}

	client, err := newCompute(ctx, g.ServiceAccountKeyFile)
	if err != nil {
		return provider.ProviderInfo{}, err
	}
	g.client = client

	if err := g.setupSSHKey(); err != nil {
		return provider.ProviderInfo{}, err
	}

	g.watchCtx, g.watchCancel = context.WithCancel(context.Background())
	g.exhaustedUntil = map[Placement]time.Time{}
	g.accepted = map[string]struct{}{}
	g.deleting = map[string]time.Time{}
	g.warned = map[string]string{}
	g.failedCreates = map[string]struct{}{}
	if g.now == nil {
		g.now = time.Now
	}

	return provider.ProviderInfo{
		ID:        path.Join("yandex", g.FolderID, g.Name),
		MaxSize:   math.MaxInt,
		Version:   Version.String(),
		BuildInfo: Version.BuildInfo(),
	}, nil
}

// Update отдаёт все ВМ группы.
//
// Инстанс в timeout или не возвращённый Update 5 циклов подряд taskscaler
// забывает без Decrease, и ВМ остаётся в каталоге навсегда. Поэтому сломанные
// ВМ удаляем здесь сами, а незнакомый статус не пропускаем.
func (g *InstanceGroup) Update(ctx context.Context, update func(instance string, state provider.State)) error {
	// до List: ВМ, принятой после снимка списка, в нём и не должно быть
	g.mu.Lock()
	accepted := slices.Collect(maps.Keys(g.accepted))
	g.mu.Unlock()

	instances, err := g.client.ListInstances(ctx, g.FolderID)
	if err != nil {
		return fmt.Errorf("could not list instances: %w", err)
	}

	seen := make(map[string]struct{}, len(instances))
	for _, instance := range instances {
		if instance.Labels[labelGroup] != g.Name {
			continue
		}
		seen[instance.ID] = struct{}{}

		if Broken(instance.Status) {
			g.deleteBroken(ctx, instance)
		}

		state, ok := MapStatus(instance.Status)
		if !ok {
			// держим в учёте, пока статус не прояснится
			g.warnUnrecognized(instance.ID, instance.Status)
			state = provider.StateCreating
		}
		g.log.Debug("instance status", "id", instance.ID, "status", instance.Status, "state", state)

		update(instance.ID, state)
	}
	for _, id := range accepted {
		if _, ok := seen[id]; !ok {
			// ВМ откатилась раньше, чем мы её увидели. fleeting ждёт её id, и без
			// него слот занят навсегда; один раз отдадим — дальше забудет сам
			g.log.Warn("accepted instance is not in the list", "id", id)
			update(id, provider.StateCreating)
		}
	}
	g.forget(accepted, seen)

	return nil
}

// deleteBroken удаляет ВМ, которая сама не вернётся, не чаще раза в
// brokenDeleteRetry: пока облако её не убрало, Update видит её снова. Ошибка
// только в лог: повторим через brokenDeleteRetry (например, при упоре в лимит
// активных операций).
func (g *InstanceGroup) deleteBroken(ctx context.Context, instance yandexapi.Instance) {
	now := g.now()

	g.mu.Lock()
	if at, ok := g.deleting[instance.ID]; ok && now.Sub(at) < brokenDeleteRetry {
		g.mu.Unlock()
		return
	}
	g.deleting[instance.ID] = now
	g.mu.Unlock()

	g.log.Warn("instance is broken, deleting", "id", instance.ID, "instance_name", instance.Name, "status", instance.Status)

	if err := g.client.DeleteInstance(ctx, instance.ID); err != nil && !errors.Is(err, yandexapi.ErrNotFound) {
		g.log.Error("could not delete broken instance", "id", instance.ID, "error", err)
	}
}

func (g *InstanceGroup) warnUnrecognized(id, status string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.warned[id] == status {
		return
	}
	g.warned[id] = status

	g.log.Warn("unrecognized instance status, reporting as creating", "id", id, "status", status)
}

// forget чистит учёт: принятые ВМ, о которых Update уже сообщил, и те, которых
// в каталоге больше нет. Если ушла удалённая нами ВМ, освободилась квота — пауза
// больше не нужна. ВМ, создание которой упало, её не снимает, даже если удаляли
// её мы: иначе упавшие ВМ создавались бы одна за другой без паузы.
func (g *InstanceGroup) forget(accepted []string, seen map[string]struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()

	for _, id := range accepted {
		delete(g.accepted, id)
	}
	for id := range g.deleting {
		if _, ok := seen[id]; !ok {
			delete(g.deleting, id)
			if _, failed := g.failedCreates[id]; !failed {
				g.endPause()
			}
		}
	}
	for id := range g.failedCreates {
		if _, ok := seen[id]; !ok {
			delete(g.failedCreates, id)
		}
	}
	for id := range g.warned {
		if _, ok := seen[id]; !ok {
			delete(g.warned, id)
		}
	}
}

// Increase возвращается, как только облако приняло запросы: инстанс с этого
// момента виден в Update как creating. Ошибки квоты, прав и конфигурации
// приходят сразу: в ответ, а если часть запросов принята — в лог; то, что
// выясняется позже (нехватка ресурсов зоны), ловит watch. Если отказали все
// запросы, следующие ждут паузы (см. admit).
func (g *InstanceGroup) Increase(ctx context.Context, delta int) (int, error) {
	delta, err := g.admit(delta)
	if delta == 0 {
		return 0, err
	}

	imageID, err := g.resolveImage(ctx)
	if err != nil {
		if ctx.Err() == nil {
			g.fail(err)
		}
		return 0, err
	}

	var (
		mu        sync.Mutex
		errs      []error
		succeeded int
	)

	var eg errgroup.Group
	eg.SetLimit(createConcurrency)

	for range delta {
		eg.Go(func() error {
			op, placement, err := g.createInstance(ctx, imageID)

			mu.Lock()
			defer mu.Unlock()

			if err != nil {
				errs = append(errs, err)
				return nil
			}

			g.log.Info("instance requested", "id", op.InstanceID(), "zone", placement.Zone, "platform_id", placement.PlatformID)
			g.watch(op, placement)
			succeeded++
			return nil
		})
	}
	_ = eg.Wait()

	err = errors.Join(errs...)
	if succeeded > 0 {
		// gRPC вместе с ошибкой ответ не передаёт: раннер увидел бы 0 принятых
		// и заказал бы всю пачку ещё раз
		if err != nil {
			g.log.Error("some instances were not requested", "succeeded", succeeded, "requested", delta, "error", err)
		}
		return succeeded, nil
	}

	// отменённый запрос раннера — не отказ облака
	if ctx.Err() == nil {
		g.fail(err)
	}
	return 0, err
}

func (g *InstanceGroup) resolveImage(ctx context.Context) (string, error) {
	if g.ImageFamily == "" {
		return g.ImageID, nil
	}

	id, err := g.client.LatestImageByFamily(ctx, g.ImageFolderID, g.ImageFamily)
	if err != nil {
		return "", fmt.Errorf("could not resolve image family %s/%s: %w", g.ImageFolderID, g.ImageFamily, err)
	}
	return id, nil
}

// createInstance перебирает варианты размещения по порядку и переходит к
// следующему при любой ошибке: авария зоны приходит под разными кодами
// (ResourceExhausted, Unavailable, FailedPrecondition "Zone is down",
// PermissionDenied на подсеть), по коду её от ошибки конфигурации не отличить.
// Ошибка конфигурации повторится во всех вариантах и вернётся вместе с ними.
func (g *InstanceGroup) createInstance(ctx context.Context, imageID string) (yandexapi.CreateOperation, Placement, error) {
	var errs []error

	for _, p := range g.orderedPlacements() {
		op, err := g.client.CreateInstance(ctx, yandexapi.CreateInstanceRequest{
			FolderID: g.FolderID,
			// имя новое на каждую попытку, чтобы не упереться в уникальность
			Name:             g.Name + "-" + randomSuffix(),
			Labels:           g.instanceLabels(),
			Metadata:         g.instanceMetadata(),
			Zone:             p.Zone,
			SubnetID:         p.SubnetID,
			PlatformID:       p.PlatformID,
			Cores:            int64(g.Cores),
			MemoryBytes:      int64(g.MemoryGB * gib),
			CoreFraction:     int64(g.CoreFraction),
			GPUs:             int64(g.GPUs),
			ImageID:          imageID,
			DiskType:         g.DiskType,
			DiskSizeBytes:    int64(g.DiskSizeGB) * gib,
			NAT:              g.NAT,
			SecurityGroupIDs: g.SecurityGroupIDs,
			ServiceAccountID: g.ServiceAccountID,
			Preemptible:      g.Preemptible,
		})
		if err == nil {
			return op, p, nil
		}

		errs = append(errs, fmt.Errorf("zone %s platform %s: %w", p.Zone, p.PlatformID, err))

		// отменённый запрос раннера — не отказ размещения
		if ctx.Err() != nil {
			break
		}
		g.deferPlacement(p)
		g.log.Warn("placement failed", "zone", p.Zone, "platform_id", p.PlatformID, "cooldown", placementCooldown, "error", err)
	}

	return nil, Placement{}, fmt.Errorf("could not create instance: %w", errors.Join(errs...))
}

// deferPlacement отправляет отказавшее размещение в конец очереди на
// placementCooldown.
func (g *InstanceGroup) deferPlacement(p Placement) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.exhaustedUntil[p] = g.now().Add(placementCooldown)
}

// orderedPlacements — размещения по кругу от стартового (см. PlacementStrategy),
// но те, что недавно отказали, идут последними: их пробуем, только если
// остальные отказали.
func (g *InstanceGroup) orderedPlacements() []Placement {
	g.mu.Lock()
	defer g.mu.Unlock()

	now := g.now()
	n := len(g.placements)

	start := 0
	switch g.PlacementStrategy {
	case strategyRoundRobin:
		start = g.nextPlacement % n
		g.nextPlacement = (start + 1) % n
	case strategyRandom:
		start = mrand.IntN(n) //nolint:gosec // выбор зоны, не криптография
	}

	ordered := make([]Placement, 0, n)
	var exhausted []Placement
	for i := range n {
		p := g.placements[(start+i)%n]
		if until, ok := g.exhaustedUntil[p]; ok && now.Before(until) {
			exhausted = append(exhausted, p)
			continue
		}
		delete(g.exhaustedUntil, p)
		ordered = append(ordered, p)
	}

	return append(ordered, exhausted...)
}

// watch берёт принятую ВМ на учёт и дожидается операции создания в фоне.
// Упавшую операцию облако откатывает само: инстанс пропадает из списка, и раннер
// запрашивает замену — к тому моменту размещение уже в конце очереди, а если
// недавно отказали все, то Increase на паузе (см. fail).
func (g *InstanceGroup) watch(op yandexapi.CreateOperation, p Placement) {
	g.mu.Lock()
	g.accepted[op.InstanceID()] = struct{}{}
	if g.watchCtx.Err() != nil {
		g.mu.Unlock()
		return // плагин остановлен
	}
	g.watchers.Add(1)
	g.mu.Unlock()

	go func() {
		defer g.watchers.Done()

		instance, err := op.Wait(g.watchCtx)
		if err == nil {
			g.log.Info("instance created", "id", instance.ID, "instance_name", instance.Name)
			g.succeed()
			return
		}
		if g.watchCtx.Err() != nil {
			return // плагин останавливается, операция здесь ни при чём
		}

		g.log.Error("instance creation failed after the request was accepted", "id", op.InstanceID(), "zone", p.Zone, "platform_id", p.PlatformID, "cooldown", placementCooldown, "error", err)

		g.mu.Lock()
		g.failedCreates[op.InstanceID()] = struct{}{}
		g.mu.Unlock()

		g.deferPlacement(p)
		if !g.tryNextPlacement() {
			g.fail(fmt.Errorf("zone %s platform %s: %w", p.Zone, p.PlatformID, err))
		}
	}()
}

func (g *InstanceGroup) instanceLabels() map[string]string {
	labels := maps.Clone(g.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	labels[labelGroup] = g.Name
	labels[labelManagedBy] = NAME
	return labels
}

func (g *InstanceGroup) instanceMetadata() map[string]string {
	metadata := maps.Clone(g.Metadata)
	if metadata == nil {
		metadata = map[string]string{}
	}
	if g.sshKeysMetadata != "" {
		metadata[metadataSSHKeys] = g.sshKeysMetadata
	}
	if g.UserData != "" {
		metadata[metadataUserData] = g.UserData
	}
	return metadata
}

func (g *InstanceGroup) Decrease(ctx context.Context, instances []string) ([]string, error) {
	if len(instances) == 0 {
		return nil, nil
	}

	var errs []error
	deleted := make([]string, 0, len(instances))

	for _, id := range instances {
		if err := g.client.DeleteInstance(ctx, id); err != nil {
			if errors.Is(err, yandexapi.ErrNotFound) {
				g.log.Warn("tried to delete an instance that does not exist", "id", id)
				deleted = append(deleted, id)
				continue
			}

			errs = append(errs, fmt.Errorf("could not delete instance %s: %w", id, err))
			continue
		}

		deleted = append(deleted, id)

		g.mu.Lock()
		g.deleting[id] = time.Time{}
		g.mu.Unlock()
	}

	err := errors.Join(errs...)
	if len(deleted) > 0 {
		// как в Increase: с ошибкой раннер не узнал бы об удалённых
		if err != nil {
			g.log.Error("some instances were not deleted", "error", err)
		}
		return deleted, nil
	}
	return nil, err
}

func (g *InstanceGroup) ConnectInfo(ctx context.Context, id string) (provider.ConnectInfo, error) {
	info := provider.ConnectInfo{ConnectorConfig: g.settings.ConnectorConfig}

	instance, err := g.client.GetInstance(ctx, id)
	if err != nil {
		return info, fmt.Errorf("could not get instance: %w", err)
	}

	info.ID = id
	info.InternalAddr = instance.InternalIP
	info.ExternalAddr = instance.ExternalIP

	return info, nil
}

func (g *InstanceGroup) Heartbeat(_ context.Context, _ string) error {
	return nil
}

func (g *InstanceGroup) Suspend(_ context.Context, _ []string) ([]string, error) {
	return nil, provider.ErrSuspendResumeNotSupported
}

func (g *InstanceGroup) Resume(_ context.Context, _ []string) ([]string, error) {
	return nil, provider.ErrSuspendResumeNotSupported
}

func (g *InstanceGroup) Shutdown(ctx context.Context) error {
	if g.watchCancel != nil {
		g.mu.Lock()
		g.watchCancel()
		g.mu.Unlock()
		g.watchers.Wait()
	}

	if g.client == nil {
		return nil
	}
	return g.client.Close(ctx)
}

func randomSuffix() string {
	b := make([]byte, 4)
	// crypto/rand.Read с Go 1.24 не возвращает ошибку
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
