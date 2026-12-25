# fleeting-plugin-yandex

> A [GitLab Runner fleeting](https://docs.gitlab.com/runner/fleet_scaling/fleeting/) plugin that autoscales CI
> workers on [Yandex Compute Cloud](https://yandex.cloud/en/services/compute): Linux over SSH and Windows over WinRM,
> placement fallback across zones/platforms, preemptible VMs, private networks. The documentation below is in Russian.

[Fleeting plugin](https://docs.gitlab.com/runner/executors/docker_autoscaler/) для GitLab Runner (executor-ы
`docker-autoscaler` и `instance`), который создаёт и удаляет виртуальные машины в
[Yandex Compute Cloud](https://yandex.cloud/ru/services/compute) под нагрузку CI-джобов. Поддерживаются Linux (SSH)
и Windows (WinRM, статический пароль).

## Как это работает

Плагин реализует интерфейс `provider.InstanceGroup` из `gitlab.com/gitlab-org/fleeting/fleeting` и запускается
GitLab Runner-ом как отдельный процесс. С облаком работает через официальный
[go-sdk v2](https://github.com/yandex-cloud/go-sdk); весь доступ к SDK спрятан за узким интерфейсом в
`internal/yandexapi`.

Instance Groups не используются: плагин сам создаёт и удаляет отдельные ВМ. Свои машины он узнаёт по label
`fleeting-group=<name>` (плюс информационный `managed-by=fleeting-plugin-yandex`) внутри каталога `folder_id`.
Имя ВМ — `<name>-<8 hex>`, но принадлежность группе определяет именно label, поэтому отдельный каталог под раннер
не обязателен — достаточно уникального `name`. Не снимайте label руками: машина выпадет из группы и будет биллиться,
пока её не удалят вручную.

По той же причине нельзя менять `name` или `folder_id` у группы, в которой есть машины: плагин перестанет их видеть,
а в облаке они останутся. Сначала уменьшите группу до нуля и дождитесь удаления машин, потом меняйте конфиг. Если
конфиг уже поменяли, удалите старые машины вручную, найдя их по label:
`yc compute instance list --folder-id <старый folder_id> --format json | jq -r '.[] | select(.labels["fleeting-group"] == "<старое имя>") | .id'`.

Публичный адрес (`nat = true`) эфемерный и освобождается вместе с ВМ, загрузочный диск создаётся с `auto_delete` —
после `Decrease` в каталоге ничего не остаётся.

## Сервисный аккаунт

Плагину нужен сервисный аккаунт с ролями на каталог:

| роль | зачем |
|---|---|
| `compute.editor` | создавать, читать и удалять ВМ и диски |
| `vpc.user` | подключать ВМ к подсети и группам безопасности |
| `vpc.publicAdmin` | только при `nat = true` — выдавать публичный адрес |
| `iam.serviceAccounts.user` на аккаунт воркеров | только при `service_account_id` — привязывать аккаунт к ВМ |
| `compute.images.user` на каталог с образом | только если образ лежит в другом каталоге |

```shell
yc iam service-account create --name gitlab-fleeting
yc resource-manager folder add-access-binding <folder_id> \
  --role compute.editor --subject serviceAccount:<sa_id>
yc resource-manager folder add-access-binding <folder_id> \
  --role vpc.user --subject serviceAccount:<sa_id>
# только при service_account_id: роль на сам аккаунт воркеров, а не на каталог
yc iam service-account add-access-binding <worker_sa_id> \
  --role iam.serviceAccounts.user --subject serviceAccount:<sa_id>
yc iam key create --service-account-name gitlab-fleeting --output yc-key.json
```

`yc-key.json` (authorized key) положите на хост раннера с правами `0600` и укажите в `service_account_key_file`
либо в переменной окружения `YC_SERVICE_ACCOUNT_KEY_FILE` (она важнее конфига). SDK сам меняет ключ на IAM-токен и
обновляет его.

Если ключ не задан, плагин берёт сервисный аккаунт, привязанный к ВМ, на которой он запущен (через metadata) — это
режим для раннер-менеджера, живущего внутри Yandex Cloud. Вне облака без ключа первый же запрос упадёт с ошибкой
авторизации.

Label `fleeting-group` прав не ограничивает: `compute.editor` действует на все ВМ каталога, а не только на машины
группы. Если в каталоге есть что-то кроме CI, заведите под раннер отдельный.

## Сборка

```shell
go build -o fleeting-plugin-yandex ./cmd/fleeting-plugin-yandex
```

## Деплой

На каждый тег `X.Y.Z` GitHub Actions собирает бинари под `linux`/`darwin` × `amd64`/`arm64`, а для Linux ещё и
пакеты `deb`/`rpm`, и прикладывает всё к
[релизу](https://github.com/AlexeySetevoi/yandex-fleeting-plugin/releases). Пакеты `deb` вдобавок публикуются в
APT-репозиторий на GitHub Pages.

Пакет кладёт бинарь в `/usr/bin/fleeting-plugin-yandex`, поэтому в конфиге раннера достаточно имени:
`plugin = "fleeting-plugin-yandex"`.

### Debian/Ubuntu: APT-репозиторий

Один репозиторий на любой Debian и Ubuntu (бинарь статический), `amd64` и `arm64`. Обновление — обычным
`apt upgrade` вместе с системой.

```shell
sudo install -d -m 0755 /etc/apt/keyrings
curl -fsSL https://alexeysetevoi.github.io/yandex-fleeting-plugin/fleeting-plugin-yandex.gpg \
  | sudo tee /etc/apt/keyrings/fleeting-plugin-yandex.gpg >/dev/null
echo "deb [signed-by=/etc/apt/keyrings/fleeting-plugin-yandex.gpg] https://alexeysetevoi.github.io/yandex-fleeting-plugin stable main" \
  | sudo tee /etc/apt/sources.list.d/fleeting-plugin-yandex.list
sudo apt update
sudo apt install fleeting-plugin-yandex
```

Проверить, что скачан ключ проекта:

```shell
gpg --show-keys /etc/apt/keyrings/fleeting-plugin-yandex.gpg
```

Отпечаток должен быть `82B3 6F97 AD8D 2A0C 4FB0  49D5 78AB 270A ED1D C16D`.

В репозитории только последняя версия; предыдущие — в релизах.

### Пакет или бинарь из релиза

```shell
# Debian/Ubuntu
curl -fsSLO "https://github.com/AlexeySetevoi/yandex-fleeting-plugin/releases/download/<версия>/fleeting-plugin-yandex_<версия>_amd64.deb"
sudo apt install ./fleeting-plugin-yandex_<версия>_amd64.deb

# RHEL/Rocky/Alma
curl -fsSLO "https://github.com/AlexeySetevoi/yandex-fleeting-plugin/releases/download/<версия>/fleeting-plugin-yandex-<версия>-1.x86_64.rpm"
sudo rpm -Uvh ./fleeting-plugin-yandex-<версия>-1.x86_64.rpm   # rpm не подписан, сначала проверьте файл
```

Для arm64 — `_arm64.deb` и `.aarch64.rpm`. Как проверить скачанное до установки — в разделе
[«Проверка подлинности»](#проверка-подлинности).

Либо просто бинарь:

```shell
curl -fsSL -o fleeting-plugin-yandex \
  "https://github.com/AlexeySetevoi/yandex-fleeting-plugin/releases/download/<версия>/fleeting-plugin-yandex-linux-amd64"
chmod +x fleeting-plugin-yandex
```

С ВМ внутри Yandex Cloud `github.com` может не открываться (в проверочном прогоне соединение не устанавливалось
вовсе, `packages.gitlab.com` отвечал через раз) — тогда скачайте пакет там, где GitHub доступен, и скопируйте на хост.
APT-репозиторий живёт на `alexeysetevoi.github.io`, это другой хост — доступность проверяйте отдельно.

### Подключение к раннеру

1. Поставить пакет либо положить бинарь на хост, где крутится `gitlab-runner` (например,
   `/etc/gitlab-runner/plugins/fleeting-plugin-yandex`, `root:root`, `0755`).
2. Указать в `plugin` секции `[runners.autoscaler]` имя (для пакета) или полный путь (для бинаря).
3. `systemctl restart gitlab-runner` — новый бинарь плагина подхватывается только при рестарте раннера. Правки
   самого `config.toml` раннер перечитывает сам.

### Проверка подлинности

- **GPG-ключ проекта** (`keys/fleeting-plugin-yandex.asc`, он же лежит в каждом релизе и на Pages) — им подписан
  APT-репозиторий (`InRelease`, `apt` проверяет его сам) и `SHA256SUMS` в релизе (`SHA256SUMS.asc`).

Остальное даёт сам GitHub (подписи Sigstore, привязанные к репозиторию, workflow, коммиту и тегу):

- **аттестация происхождения** (build provenance) — на каждый файл релиза: бинари, `deb`, `rpm`, SBOM, `SHA256SUMS`;
- **аттестация SBOM** — к каждому бинарю и пакету привязан SBOM (SPDX, снят с бинаря через syft); сами
  `*.spdx.json` тоже лежат в релизе;
- **неизменяемые релизы** — тег и файлы после публикации подменить нельзя, GitHub сам выпускает аттестацию релиза;
- `SHA256SUMS` — для проверки целостности без `gh`;
- сборка воспроизводима (`-trimpath`, время из коммита, фиксированный `buildhost` в rpm): пересборка тега на
  свежем клоне даёт те же контрольные суммы бинарей и пакетов, что в релизе. SBOM-файлы не совпадут — в них время
  генерации.

Проверить воспроизводимость самому:

```shell
git clone --branch <версия> https://github.com/AlexeySetevoi/yandex-fleeting-plugin.git && cd yandex-fleeting-plugin
GITHUB_TOKEN=$(gh auth token) goreleaser release --clean --skip=publish   # токен нужен только для текста changelog
grep -v spdx.json dist/SHA256SUMS | sort   # сравнить с SHA256SUMS из релиза
```

```shell
R=AlexeySetevoi/yandex-fleeting-plugin
F=fleeting-plugin-yandex_<версия>_amd64.deb

gh attestation verify $F -R $R                                                    # происхождение
gh attestation verify $F -R $R --predicate-type https://spdx.dev/Document/v2.3    # SBOM
gh release verify <версия> -R $R                                                  # релиз не подменён
gh release verify-asset <версия> $F -R $R                                         # файл именно из этого релиза

# без gh: подпись SHA256SUMS ключом проекта
gpg --show-keys fleeting-plugin-yandex.asc   # сначала сверить отпечаток, см. ниже
gpg --import fleeting-plugin-yandex.asc
gpg --verify SHA256SUMS.asc SHA256SUMS
sha256sum -c SHA256SUMS --ignore-missing
```

Отпечаток ключа должен быть `82B3 6F97 AD8D 2A0C 4FB0  49D5 78AB 270A ED1D C16D`. Если он другой, дальше не идите:
ключ лежит рядом с подписью, и подменить их можно вместе.

Нужен свежий `gh` с [cli.github.com](https://cli.github.com/): в 2.46 из репозитория Ubuntu команд `attestation` и
`release verify` ещё нет.

Сами пакеты не подписаны: `rpm -K` и `dnf` подпись не видят; для `apt` подписан репозиторий, для файлов из
релиза — `SHA256SUMS`.

## Конфигурация (`plugin_config`)

| поле | обязательное | описание |
|---|---|---|
| `name` | да | имя группы: префикс имён ВМ и значение label. `^[a-z][-a-z0-9]*$`, до 54 символов |
| `folder_id` | да | каталог, в котором создаются ВМ |
| `service_account_key_file` | нет | путь к authorized key; см. «Сервисный аккаунт» |
| `zone` | да* | зона доступности, например `ru-central1-a` |
| `subnet_id` | да* | подсеть **в этой же зоне** |
| `platform_id` | нет | платформа, по умолчанию `standard-v3` |
| `placements` | да* | список `{zone, subnet_id, platform_id}` вместо трёх полей выше, см. ниже |
| `placement_strategy` | нет | с какого варианта `placements` начинать: `ordered` (по умолчанию), `round_robin`, `random` |
| `cores` | да | число vCPU |
| `memory_gb` | да | RAM в ГБ, можно дробное (`0.5`) |
| `core_fraction` | нет | гарантированная доля vCPU в %, по умолчанию `100` |
| `gpus` | нет | число GPU (нужна GPU-платформа) |
| `image_id` | да** | ID образа |
| `image_family` | да** | семейство образа; последний образ ищется при каждом запросе ВМ раннером |
| `image_folder_id` | нет | каталог семейства, по умолчанию `standard-images` (публичные образы) |
| `disk_type` | нет | тип загрузочного диска, по умолчанию `network-ssd` |
| `disk_size_gb` | да | размер загрузочного диска, не меньше минимального для образа |
| `nat` | нет | выдать публичный адрес |
| `security_group_ids` | нет | группы безопасности интерфейса |
| `service_account_id` | нет | сервисный аккаунт, привязываемый к ВМ (например, для pull из Container Registry) |
| `preemptible` | нет | прерываемые ВМ, см. ниже |
| `labels` | нет | дополнительные labels; `fleeting-group` и `managed-by` зарезервированы |
| `metadata` | нет | дополнительные ключи metadata; `ssh-keys` и `user-data` зарезервированы |
| `user_data` / `user_data_file` | нет | cloud-init (Linux) или `#ps1`-скрипт (Windows); файл читается один раз при старте |

\* либо `zone` + `subnet_id` (+ `platform_id`), либо `placements`. \*\* ровно одно из двух.

Конфиг разбирается строго: незнакомый ключ в `plugin_config` (опечатка вроде `preemtible`) или значение не того типа —
ошибка при старте раннера, а не молча проигнорированная настройка.

Набор допустимых сочетаний `cores` / `memory_gb` / `core_fraction` зависит от платформы — см.
[уровни производительности](https://yandex.cloud/ru/docs/compute/concepts/performance-levels). Недопустимое
сочетание API отклонит при создании ВМ, ошибка будет в логе раннера.

Джоба на воркере может прочитать metadata-сервис (`169.254.169.254`): `user_data`, все ключи `metadata` и IAM-токен
аккаунта из `service_account_id`. Поэтому не кладите туда секреты, а воркерам заведите отдельный сервисный аккаунт с
минимумом ролей — ни в коем случае не аккаунт самого плагина.

## Фолбэк по зонам и платформам (`placements`)

```toml
[runners.autoscaler.plugin_config]
  # ...
  placements = [
    { zone = "ru-central1-a", subnet_id = "e9b..." },
    { zone = "ru-central1-b", subnet_id = "e2l...", platform_id = "standard-v2" },
  ]
```

Для каждой новой ВМ варианты пробуются по кругу от стартового, и к следующему плагин переходит **при любой ошибке**:
авария зоны приходит под разными кодами, и по коду её от ошибки конфигурации не отличить. Вживую во время аварий
наблюдались `RESOURCE_EXHAUSTED` («Service is overloaded»), `FAILED_PRECONDITION` («Zone is down» — закрытая
ru-central1-c), `PERMISSION_DENIED` на подсеть зоны и `UNAVAILABLE`. Ошибка конфигурации (права, неверный образ)
повторится во всех вариантах и вернётся раннеру вместе с ошибками всех зон. Вариант, в котором создание не удалось —
сразу или позже, в операции, — уходит в конец очереди на 10 минут.

Стартовый вариант задаёт `placement_strategy`:

- `ordered` (по умолчанию) — всегда первый из списка, остальные только как фолбэк: все ВМ в одной зоне, пока она жива;
- `round_robin` — каждая новая ВМ начинает со следующего варианта: ВМ раскладываются по зонам по очереди;
- `random` — со случайного.

```toml
  placement_strategy = "round_robin"
  placements = [
    { zone = "ru-central1-a", subnet_id = "e9b..." },
    { zone = "ru-central1-b", subnet_id = "e2l..." },
    { zone = "ru-central1-d", subnet_id = "fl8..." },
  ]
```

Варианты, которые недавно отказали (см. ниже), при любой стратегии идут в конец очереди.

Отказ бывает двух видов, и обрабатываются они по-разному:

- **сразу, в ответе на запрос** (квота, права, конфигурация) — следующий вариант пробуется тут же, в том же запросе
  раннера;
- **позже, в результате операции создания** (нехватка ресурсов, авария зоны и т. п.) — к этому моменту запрос уже принят, а плагин
  ответил раннеру. За операцией следит фоновая горутина: ошибка пишется в лог раннера
  (`instance creation failed after the request was accepted`), размещение на 10 минут уходит в конец очереди,
  облако откатывает ВМ, раннер замечает её пропажу и запрашивает замену — она идёт уже в следующее размещение.
  Если недавно отказали все варианты, они не выключаются, а пробуются по кругу от стартового: при `ordered` — в
  порядке из конфига, при `round_robin` и `random` — с того, который выбрала стратегия.

Если часть ВМ пачки облако приняло, а часть отклонило, раннер получает число принятых без ошибки, а отказы пишутся
в лог (`some instances were not requested`): остальное он запросит сам в следующем цикле.

### Пауза, когда отказали все варианты

Раннер повторяет `Increase` каждые 2 секунды, и без паузы каждый повтор — это ВМ и диск, которые тут же откатываются.
Поэтому, если ни один запрос пачки не принят или операция создания упала, а все варианты за последние 10 минут
отказали, плагин на время перестаёт ходить в облако. Пока есть хоть один вариант, который недавно не отказывал, упавшая
операция паузу не включает: следующая ВМ сразу идёт туда. С единственным вариантом пауза наступает после любого отказа.

- Пауза начинается с 10 секунд и удваивается с каждым отказом подряд до 5 минут; ВМ, упавшие разом, — один отказ.
  Раннер в это время получает ошибку `backing off after N failed attempts` с причиной последнего отказа.
- После паузы плагин запрашивает одну пробную ВМ и, пока она создаётся, новых не просит (но не дольше 5 минут).
- Как только какая-нибудь ВМ дошла до `RUNNING`, пауза сбрасывается и ВМ снова идут пачкой.
- Когда из каталога пропала ВМ, которую удалил сам плагин, пауза кончается досрочно: квота освободилась, и плагин сразу
  запрашивает одну пробную ВМ. ВМ, которую после неудачного создания откатило облако, паузу не снимает.

Поэтому `max_instances` может быть больше, чем позволяет квота: упёршись в неё, плагин ждёт, пока освободится одна из
его ВМ. Если квоту освободил кто-то другой, плагин узнает об этом только после паузы, то есть не позже чем через
5 минут.

Плагин не ждёт создания ВМ: цикл раннера однопоточный, и пока `Increase` не вернулся, не обновляются состояния и не
удаляются простаивающие машины. Запросы уходят параллельно (до 5 одновременно), принятая ВМ сразу видна раннеру как
`creating`. Вживую `Increase` на 4 ВМ возвращается за 2 секунды, все четыре доходят до `RUNNING` за 44 секунды —
столько же, сколько одна.

Что проверено на живом облаке:

- превышение квоты (`The limit on maximum number of cores has exceeded`) приходит как `RESOURCE_EXHAUSTED` сразу в
  ответе на запрос. Фолбэк на неё сработает, но не поможет: квота общая на все зоны облака, следующий вариант упадёт
  с той же ошибкой, и начнётся пауза;
- платформа, которой нет в зоне (`platform "standard-v1" is unavailable in zone "ru-central1-d"`), — это
  `FAILED_PRECONDITION`: плагин перейдёт к следующему варианту, а этот уйдёт в конец очереди на 10 минут;
- авария зоны (08.10.2026, ru-central1-b) приходила по очереди как `PERMISSION_DENIED` на подсеть и
  `RESOURCE_EXHAUSTED` «Service is overloaded», закрытая ru-central1-c — как `FAILED_PRECONDITION` «Zone is down»;
  со списком c, b, a, d все ВМ создались в a.

Настоящую нехватку ресурсов зоны по заказу не воспроизвести, поэтому её код вживую не подтверждён. От кода это и
не зависит: на следующий вариант плагин переходит при любой ошибке, а сам код виден в логе раннера.

## Пример: Linux-раннер по SSH

```toml
[[runners]]
  name = "yandex-docker-autoscaler"
  executor = "docker-autoscaler"

  [runners.docker]
    image = "alpine:latest"

  [runners.autoscaler]
    plugin = "/etc/gitlab-runner/plugins/fleeting-plugin-yandex"

    capacity_per_instance = 1
    max_use_count = 10
    max_instances = 10
    instance_ready_command = "cloud-init status --wait || test $? -eq 2"

    [runners.autoscaler.plugin_config]
      name                     = "ci-linux"
      folder_id                = "b1g..."
      service_account_key_file = "/etc/gitlab-runner/yc-key.json"
      zone                     = "ru-central1-a"
      subnet_id                = "e9b..."
      cores                    = 4
      memory_gb                = 8
      image_family             = "ubuntu-2404-lts"
      disk_size_gb             = 50
      nat                      = true
      security_group_ids       = ["enp..."]   # входящий 22 только с адреса раннер-менеджера, исходящий открыт
      user_data_file           = "/etc/gitlab-runner/docker-cloud-init.yaml"

    [runners.autoscaler.connector_config]
      username = "ubuntu"
      protocol = "ssh"
      use_external_addr = true

    [[runners.autoscaler.policy]]
      idle_count = 1
      idle_time  = "20m0s"
```

SSH-ключ: плагин при старте генерирует пару ed25519 и кладёт публичную часть в metadata `ssh-keys` каждой ВМ в виде
`<username>:<ключ>` — cloud-init образа создаёт этого пользователя с sudo. Вход под `root` на стандартных образах
закрыт, поэтому `username` по умолчанию `ubuntu`. Свой ключ — `use_static_credentials = true` + `key_path` в
`connector_config`: плагин возьмёт из него публичную часть.

Включённый на уровне организации OS Login этому не мешает (проверено вживую): он действует только на ВМ с metadata
`enable-oslogin=true`, а плагин её не ставит. Не добавляйте этот ключ в `metadata` — ключ из `ssh-keys` перестанет
приниматься.

`use_external_addr = true` нужен, когда раннер-менеджер снаружи облака и ходит на ВМ по публичному адресу (тогда
обязателен и `nat = true`). Если менеджер в той же сети VPC — уберите оба: подключение пойдёт по внутреннему адресу,
публичные адреса не тратятся.

Ключ хоста при входе по SSH не проверяется: так устроена библиотека fleeting, и плагин на это повлиять не может.
Поэтому, где возможно, ходите на воркеры по внутреннему адресу или через VPN.

`instance_ready_command` обязателен, если Docker ставится через cloud-init: ВМ переходит в `RUNNING` раньше, чем
cloud-init закончит работу, и без проверки первая джоба упадёт на отсутствующем Docker.

### Docker через cloud-init

```yaml
#cloud-config
package_update: true
packages:
  - docker.io
runcmd:
  - usermod -aG docker ubuntu
  - systemctl enable --now docker
```

Быстрее и надёжнее — собрать свой образ с уже установленным Docker (Packer) и указать его через `image_id` или
`image_family` + `image_folder_id`.

Пример проверен целиком под настоящим `gitlab-runner` 19.4 (executor `docker-autoscaler`, прерываемые воркеры,
Docker через cloud-init, `idle_count = 0`): две параллельные джобы подняли две ВМ, готовность воркера — 1,5–2 минуты
от запроса (создание ВМ + установка Docker), после `idle_time` обе ВМ удалены вместе с дисками.

## Приватная сеть: воркеры без публичных адресов

Если раннер-менеджер живёт в той же сети VPC (или ходит в неё по VPN), публичные адреса воркерам не нужны: уберите
`nat` из `plugin_config` и `use_external_addr` из `connector_config` — подключение пойдёт по внутреннему адресу.
Чтобы воркеры при этом ходили наружу (`apt`, `docker pull`, клонирование репозиториев), подсети нужен NAT-шлюз:

```shell
yc vpc gateway create --name ci-runner-nat
yc vpc route-table create --name ci-runner-nat --network-name <сеть> \
  --route destination=0.0.0.0/0,gateway-id=<gateway_id>
yc vpc subnet update <подсеть> --route-table-id <route_table_id>
```

Таблица маршрутов привязывается к каждой подсети отдельно — при `placements` в нескольких зонах не забудьте про все.

Менеджеру внутри облака ключ не нужен: привяжите сервисный аккаунт к его ВМ и не задавайте
`service_account_key_file` — плагин возьмёт токен из metadata-сервиса.

Схема проверена вживую: smoke-тест с ВМ внутри сети, без ключа и без `nat`, вход на воркер по внутреннему адресу,
`curl ifconfig.me` с воркера возвращает адрес NAT-шлюза. Менеджеру снаружи облака (без VPN) эта схема недоступна —
ему нужны `nat = true` и `use_external_addr = true`.

## Прерываемые ВМ (`preemptible`)

Прерываемые ВМ в разы дешевле, но облако может остановить их в любой момент и обязательно останавливает через
24 часа. Остановленная машина получает статус `STOPPED`; плагин удаляет её сам и отдаёт `deleting`, а taskscaler
при необходимости создаёт новую. Состояние `timeout` плагин не отдаёт: такой инстанс taskscaler забывает без
удаления, и ВМ остаётся в каталоге. Джоба, выполнявшаяся на прерванной машине, упадёт — для таких раннеров
имеет смысл `retry` в `.gitlab-ci.yml` и небольшой `max_use_count`.

По той же причине не останавливайте ВМ группы руками — плагин машины только создаёт и удаляет, остановленная будет
снесена.

## Пример: Windows-раннер по WinRM

Compute API не генерирует и не отдаёт пароль администратора, поэтому для WinRM обязателен
`use_static_credentials = true` и непустой `password` — без них плагин не стартует. Учётные данные должны быть в самом
образе: собственный образ (Packer + QEMU) с запечённым паролем `Administrator`, включённым WinRM и HTTPS-слушателем.

```toml
[[runners]]
  name = "yandex-windows"
  executor = "instance"     # джобы идут прямо в шелле ВМ, Docker на Windows не нужен
  shell = "powershell"

  [runners.autoscaler]
    plugin = "fleeting-plugin-yandex"
    capacity_per_instance = 1
    max_use_count = 20
    max_instances = 2
    # WinRM отвечает раньше, чем образ реально готов: проверяем то, что нужно джобам
    instance_ready_command = 'if not exist "C:\UE_5.8\Engine" exit 1'

    [runners.autoscaler.plugin_config]
      name               = "ci-windows"
      folder_id          = "b1g..."
      zone               = "ru-central1-a"
      subnet_id          = "e9b..."
      cores              = 8
      memory_gb          = 16
      image_id           = "fd8..."     # свой Windows-образ
      disk_size_gb       = 120
      security_group_ids = ["enp..."]   # 5986 только с адреса раннер-менеджера

    [runners.autoscaler.connector_config]
      username = "Administrator"
      password = "<пароль>"
      protocol = "winrm+https"
      use_static_credentials = true
      timeout = "45m"
```

Схема проверена вживую под `gitlab-runner` 19.4: образ Windows Server 2022 (virtio-драйверы из `virtio-win`,
сборка на `virtio-scsi`, BIOS/MBR) загрузился без доработок, PowerShell-джоба выполнилась, после `idle_time` ВМ
удалена. Первая ВМ из свежего образа создаётся около 4 минут, доступ по WinRM появляется примерно через минуту
после `RUNNING`.

Что нужно знать:

- **`winrm+https`, а не `winrm`.** Коннектор раннера ходит по NTLM без шифрования сообщений, поэтому по HTTP он
  работает только с `AllowUnencrypted=true` на стороне Windows. По HTTPS библиотека fleeting
  сертификат не проверяет: самоподписанный подойдёт, но подмену сервера никто не заметит. Поэтому WinRM — только по
  доверенной сети: внутренний адрес или VPN.
- **Импорт образа: qcow2 только со сжатием zlib.** Образ со сжатием zstd (`compression_type=zstd`) Compute отклоняет
  за секунды с невнятной ошибкой `url source invalid`, хотя ссылка рабочая. Конвертация:
  `qemu-img convert -O qcow2 -c -o compression_type=zlib in.qcow2 out.qcow2`. Дальше — загрузка в Object Storage,
  подписанная ссылка и `yc compute image create --os-type windows --source-uri <ссылка>`.
- **`user_data` для Windows работает, только если в образе есть агент, исполняющий user-data (cloudbase-init).**
  В образе без него ключ игнорируется — пароль и WinRM должны быть настроены при сборке.
- **Windows-образы из маркетплейса Yandex Cloud** (Windows Server 2016/2022/2025 от партнёров) существуют, но
  создание ВМ из них требует проверки Microsoft SPLA на уровне облака: без подтверждённого почтового адреса и
  флага от аккаунт-менеджера API отвечает `Product license prohibits usage of product(s)`. Плагин на этих образах
  не проверялся. Лицензирование собственного образа — на вашей стороне.
- Пароль лежит в `config.toml` открытым текстом: права `0600`, порт 5986 — только с адреса раннер-менеджера.

## Расписание: тёплая машина в рабочие часы

Сколько машин держать в простое, решает не плагин, а сам GitLab Runner через `[[runners.autoscaler.policy]]` с
полями `periods` (unix-cron) и `timezone`:

```toml
# базовая политика: ночью и в выходные скейлимся до нуля
[[runners.autoscaler.policy]]
  idle_count = 0
  idle_time  = "20m0s"

# будни 9:00–17:59 МСК: одна машина всегда тёплая
[[runners.autoscaler.policy]]
  periods    = ["* 9-17 * * mon-fri"]
  timezone   = "Europe/Moscow"
  idle_count = 1
  idle_time  = "10h0m0s"
```

Применяется последний совпавший блок. **Грабли:** taskscaler отсчитывает `idle_time` от создания ВМ, а не от её
готовности. Если образ разворачивается долго (Windows), а `idle_time` сопоставим с этим временем, тёплая машина будет
сноситься и пересоздаваться по кругу. В «тёплом» блоке ставьте `idle_time` больше самого окна — вечером машину удалит
базовая политика. С `preemptible` тёплая машина всё равно проживёт не дольше 24 часов.

## CI/CD

- `.github/workflows/ci.yml` — на каждый пуш в `main` и pull request: `go mod tidy -diff`, `go mod verify`, `vet`,
  тесты с `-race` (покрытие — в summary джобы), `golangci-lint` (`.golangci.yml`) и пробная сборка релиза
  [GoReleaser](https://goreleaser.com/)-ом без публикации — конфиг релиза проверяется постоянно, а не в момент выпуска.
  Из пробных `deb` собирается APT-репозиторий одноразовым ключом, и пакет ставится через `apt` в чистых
  `ubuntu:26.04`, `ubuntu:24.04`, `debian:13` на `amd64` и `arm64` (`scripts/test-apt-repo.sh`).
- `.github/workflows/release.yml` — на тег `X.Y.Z`: сначала весь `ci`, затем GoReleaser (`.goreleaser.yaml`) собирает
  бинари `linux/darwin` × `amd64/arm64`, `deb`/`rpm`, SBOM и `SHA256SUMS` и создаёт релиз-черновик; `SHA256SUMS`
  подписывается ключом проекта, выпускаются аттестации, собирается APT-репозиторий (`scripts/build-apt-repo.sh`) и
  выкладывается на Pages, и последним шагом релиз публикуется. Ключ — в секретах `APT_SIGNING_KEY` и
  `APT_SIGNING_PASSPHRASE`.
- `.github/workflows/govulncheck.yml` — `govulncheck` на пуш и раз в неделю. Отдельно от `ci`, чтобы уязвимость в
  зависимости, для которой ещё нет исправления, была видна, но не блокировала релизы.
- `.github/dependabot.yml` — еженедельные обновления Go-модулей и экшенов. Экшены закреплены по SHA коммита.

Выпуск версии: `git tag 1.0.0 && git push origin 1.0.0`. Создавать релиз руками в интерфейсе не нужно и нельзя:
релизы неизменяемые (immutable releases), к опубликованному релизу файлы не добавить.

## Suspend/Resume

Не поддерживаются: `Decrease` всегда удаляет ВМ.

## Разработка

```shell
go build ./...
go vet ./...
go test ./... -count=1 -race
golangci-lint run ./...
goreleaser release --snapshot --clean --skip=publish   # локальная пробная сборка релиза, нужен syft
```

Тесты работают без доступа к облаку:

- `provider.InstanceGroup` — на фейковой реализации `yandexapi.Compute`: отбор своих ВМ по label, сборка запроса
  (labels, metadata, размеры, значения по умолчанию), фолбэк по `placements` (и сразу, и после упавшей операции, с возвратом размещения по таймауту), `Increase` не
  блокируется на операциях, частичный успех `Increase`, `Decrease`
  с уже удалённой ВМ, ошибки `Init`;
- `internal/yandexapi` — через настоящий go-sdk к локальному gRPC-серверу с фейковыми Instance/Image/Operation-сервисами
  (аналог httptest): пагинация, передача IAM-токена, содержимое `CreateInstanceRequest`, ожидание операции, ошибка в
  результате операции, отмена по контексту;
- разбор конфига тем же путём, что в бою (TOML → JSON → структура), включая все примеры `toml` из этого README:
  пример, который плагин не примет, уронит тест;
- валидация конфига и маппинг статусов, включая сверку с enum из API — новый статус в SDK уронит тест. В бою
  незнакомый статус пишется в лог, а ВМ отдаётся раннеру как `creating`.

Покрытие: `go test ./... -coverprofile=coverage.out && go tool cover -func=coverage.out`.

### Смоук-тест на реальном каталоге

Фейковый сервер не знает, как ведёт себя настоящее облако (коды ошибок при нехватке ресурсов, время до `RUNNING`,
работа `ssh-keys` на конкретном образе) — это проверяет `cmd/smoketest`: Init →
Increase(`-count`, по умолчанию 1) → ожидание `RUNNING` → ConnectInfo → реальный вход по SSH/WinRM тем же пакетом `fleeting/connector`,
что использует GitLab Runner → Decrease → Shutdown. Создаёт настоящую ВМ (и удаляет её, если не задан `-keep`).
В конце удаляется вся группа `-name` (по умолчанию `smoketest`), поэтому не указывайте имя группы раннера. Если в группе
уже есть ВМ, в том числе после `-keep`, тест не запустится.

```shell
YC_SERVICE_ACCOUNT_KEY_FILE=yc-key.json go run ./cmd/smoketest \
  -folder-id=b1g... -zone=ru-central1-a -subnet-id=e9b... \
  -image-family=ubuntu-2404-lts -nat
```

Реальные коды ошибок удобно смотреть одиночными прогонами с заведомо невыполнимым запросом — ВМ при этом не
создаётся:

```shell
... -cores=80 -memory-gb=80 -core-fraction=100        # сверх квоты -> RESOURCE_EXHAUSTED
... -zone=ru-central1-d -subnet-id=... -platform-id=standard-v1   # платформы нет в зоне -> FAILED_PRECONDITION
```

Остальные флаги — `go run ./cmd/smoketest -h`.

## Лицензия

[MIT](LICENSE).
