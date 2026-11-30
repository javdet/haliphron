# Окружения агента (environments) — план этапов 1 и 2

Статус: этап 1 реализован (ветка `agent-environments`), этап 2 — план.

## 1. Цель

Агенту, помимо репозитория, скилов и MCP, нужна среда: тулчейн языка (Go, JDK,
Python), CLI (terraform, kubectl, helm), прочие утилиты. В образ агента это не
кладём — он и так несёт три CLI, node, gh и glab, а каждая роль хочет свой набор.

Окружение — это заранее подготовленный том, который:

- выбирается **в роли** по имени (`environments: ["go-1.24", "terraform-1.9"]`);
- монтируется в pod агента **только для чтения** в `/opt/env/<name>`;
- добавляет `/opt/env/<name>/bin` в `PATH` агента, так что `go`, `terraform`
  вызываются коротким именем.

Этапы:

| Этап | Что | Здесь |
|---|---|---|
| 1 | Монтирование окружений в Kubernetes и привязка к роли: каталог окружений кластера, спека, размещение, Job, entrypoint, UI | §4 |
| 2 | Подготовка содержимого: соглашение о раскладке, манифест окружения, how-to и примеры (PVC + Job-наполнитель, OCI-образ). Готовит оператор вручную | §5 |
| 3 | Docker host: скачивание бинарников в каталог хоста и bind-mount | вне плана, см. §8 |

## 2. Что есть сейчас

| Слой | Где | Что важно |
|---|---|---|
| Роль | `backend/app/role.go` `roleSpec`, `parseRole`, `PutRole` | jsonb; неизвестные ключи игнорируются; валидация — только то, что сломается позже |
| Admission | `backend/run/spec.go` `Role` → `RenderedRunSpec` | роль разворачивается в спеку |
| Спека | `api/run/v1/runspec.go` `RuntimeSpec` | едет в lease и в CRD; `make generate chart-gen`, `drift_test.go` |
| Регистрация/heartbeat | `api/cluster/v1/register.go`, `heartbeat.go` `ClusterFacts`; `backend/app/report.go`; `backend/store/clusters.go` `RecordHeartbeat` | пустой массив `runtimes` = «не изменилось» |
| Размещение | `backend/store/runs.go` `PlaceQueued` / `pickCluster` | фильтр по `status`, квоте, `runtimes`, exclusions. **`role.clusterSelector` нигде не применяется** |
| Lease | `db/queries/lease.sql`, `clusterv1.Feature` | образец: `FeatureExtraRepos` + `spec ? 'extraRepos'`. `ControllerFeatures` — общий список для **обоих** контроллеров |
| Job | `controller/launcher/job.go` `volumeMounts`/`volumes`, `Builder` | 4 emptyDir + Secret + ConfigMap; `readOnlyRootFilesystem`, uid 1000, `fsGroup` 1000 |
| Preflight | `controller/materialize/materialize.go` `preflight`, `preflightJob` (dry-run create) | отказ → `AckRejection` → exclusion кластера → перепланирование |
| Namespace агентов | `deploy/charts/haliphron-runtime/templates/namespace.yaml` | PSA `restricted`, `enforce-version: latest` |
| Env агента | `image/entrypoint/runtimes.go` `baseEnv` | процесс агента получает **явный** список; `env` роли доходит до него через `agent-env.json` в Secret, если имя не зарезервировано (`runv1.AgentEnvName`) |
| Git в образе | `image/entrypoint/git.go` | свой `PATH` из окружения контейнера |
| Docker host | `dockerhost/launcher/launcher.go` | именованные тома + bind; окружения не поддерживает |

## 3. Решения

### 3.1. Роль знает имя, кластер знает источник

Роль хранит только имена. Откуда берётся окружение — PVC или OCI-образ, какой
claim, какой digest — это факт кластера, как namespace или ServiceAccount в
`launcher.Builder`. Следствия:

- одна роль работает на кластерах с разным хранилищем;
- backend не хранит имён PVC и ссылок на образы и не может попросить
  смонтировать произвольный том: монтируется только то, что оператор явно
  перечислил в конфигурации контроллера (allow-list);
- в CRD видно `spec.runtime.environments: [{name: go-1.24}]` — секрета там нет.

### 3.2. Каталог окружений — в values чарта `haliphron-runtime`

```yaml
environments:
  # Тип image требует Kubernetes с включённым ImageVolume (см. §6).
  # Без этого флага контроллер не стартует, если в списке есть image.
  imageVolumes: false
  items:
    - name: go-1.24
      pvc:
        claimName: env-go-1-24        # в namespace агентов, RWX или ROX
    - name: terraform-1.9
      image:
        reference: registry.example.com/haliphron-env/terraform@sha256:…
        pullPolicy: IfNotPresent
        # pullSecrets: [regcred]      # добавляются к imagePullSecrets pod'а
```

Чарт → ConfigMap/конфиг контроллера → `controller/config`. При старте
контроллер валидирует список и падает на ошибке: неверное имя, повтор, ни одного
источника или два, `image` без `imageVolumes`. Отвергнутые альтернативы:

- **Discovery PVC по метке** `haliphron.io/environment`. Не покрывает `image`, и
  список монтируемого определял бы любой, кто может создать PVC в namespace
  агентов, а не конфигурация, которую видно в GitOps.
- **CRD `AgentEnvironment`.** Новая поверхность контракта (генерация, drift,
  документ) ради ручной подготовки, где хватает статической конфигурации.
  Вернуться к нему, если подготовку когда-нибудь перенесём в UI.
- **hostPath.** Запрещён PSA `restricted` и открыл бы недоверенному pod'у ФС ноды.

### 3.3. Размещение: контроллер объявляет готовые окружения

Pull-модель сохраняется: backend в кластер не ходит, контроллер сам сообщает,
что у него есть.

- `RegisterRequest.Environments []string` и `ClusterFacts.Environments *[]string`
  в heartbeat. Семантика **не такая, как у `runtimes`**: отсутствие поля значит
  «не изменилось», `[]` — «окружений нет». Иначе пропажу последнего окружения
  нельзя сообщить.
- Сообщаются только **готовые**: у `pvc` claim существует и `Bound`, у `image` —
  всегда, если включён `imageVolumes`. PVC в режиме RWO сообщается с
  предупреждением в лог: на одноузловом кластере такое работает.
- `clusters.environments text[] NOT NULL DEFAULT '{}'` (миграция `0024`).
- `pickCluster`: `AND c.environments @> $3::text[]`, где `$3` — имена из
  `spec->'runtime'->'environments'`. Docker host и старые контроллеры ничего не
  объявляют, поэтому такие runs к ним не попадают.
- Защита в глубину, по образцу extraRepos: `FeatureEnvironments` в lease poll и
  `AND ($7 OR NOT (spec->'runtime' ? 'environments'))` в `lease.sql`. Её
  закрывает случай отката контроллера, когда в `clusters.environments` остался
  устаревший список. `ControllerFeatures` придётся разделить на k8s- и
  docker-список: docker host эту фичу объявлять не должен.
- Если окружение пропало между размещением и lease, preflight контроллера
  отказывает с `RejectInvalidSpec`, кластер исключается, run перепланируется
  (механизм уже есть).
- Пока ни один кластер не объявил окружение, run висит в `Queued` без кластера.
  Admission такой run **не** отвергает: кластер может быть просто офлайн.
  Причину показывает UI (§4.8).

### 3.4. Форма в спеке

```go
// RuntimeSpec
// Environments are mounted read-only under MountEnvironments/<name>, and each
// one's bin/ is appended to the agent's PATH. The source of each — a PVC or an
// image — is the cluster's, named in the controller's configuration.
// +optional
// +listType=map
// +listMapKey=name
// +kubebuilder:validation:MaxItems=8
Environments []EnvironmentRef `json:"environments,omitempty"`

type EnvironmentRef struct {
    // +kubebuilder:validation:MinLength=1
    // +kubebuilder:validation:MaxLength=63
    // +kubebuilder:validation:Pattern=`^[a-z0-9][a-z0-9._-]{0,62}$`
    Name string `json:"name"`
}
```

Структура, а не `[]string`, чтобы позже добавить поля (например, `optional`) без
смены типа. `listType=map` даёт уникальность имён на уровне схемы CRD. Одна
функция `runv1.EnvironmentName(name) error` используется в `PutRole`, в
конфиге контроллера, в launcher и в entrypoint. Неверное имя отвергается, а не
исправляется — по правилу `ArtifactKey` и `ExtraRepoPath`.

Имя версионное (`go-1.24`, не `go`): окружение неизменяемо, обновление — это
новое имя (§5.4). Иначе две попытки одного run'а увидят разный тулчейн.

### 3.5. PATH: окружение добавляет, но не подменяет

`/opt/env/<name>/bin` **дописывается в конец** `PATH`, в порядке из роли.
Инструменты образа (git, node, gh, glab, jq, rg, curl) всегда выигрывают. Причины:

- `claude` — node-скрипт с `#!/usr/bin/env node`. Окружение со своим node 18 в
  начале `PATH` сломало бы сам CLI агента;
- git-фазы entrypoint'а работают с токеном. Им `PATH` с окружениями **не
  передаётся вообще** — `git.go` остаётся как есть. Иначе том мог бы подложить
  свой `git` процессу, который видит токен.

Если роли нужен более новый node, это ограничение мешает. Такой случай решается
отдельно и явно, а не порядком в `PATH`.

## 4. Этап 1 — монтирование и привязка к роли

### 4.0. Спайк (до кода, на тестовом кластере)

1. ImageVolume: версия k8s и container runtime (containerd ≥ 2.1 / CRI-O),
   включён ли feature gate. Фича beta с 1.33, а включена ли по умолчанию,
   зависит от версии, — проверить на целевых кластерах.
2. **PSA `restricted` и тип тома `image`**: допускает ли его
   `enforce-version: latest` на этих версиях. Если нет, источник `image` на этих
   кластерах блокирован: ослаблять PSA namespace агентов нельзя.
3. Если gate выключен, API server молча выбрасывает поле `image` из pod spec.
   Проверить, что dry-run create возвращает Job уже без тома, — это нужно для
   проверки в 4.4.
4. PVC RWX (NFS/CephFS/Longhorn) с `readOnly: true`: kubelet не делает chown по
   `fsGroup` для RO-тома, поэтому uid 1000 читает файлы только при правах
   `a+rX` — подтвердить.

### 4.1. `api/`

- `RuntimeSpec.Environments`, `EnvironmentRef`, `EnvironmentName`,
  `MaxEnvironments = 8`.
- Константы: `MountEnvironments = "/opt/env"`, `EnvEnvironments =
  "HALIPHRON_ENVIRONMENTS"`.
- `clusterv1`: `RegisterRequest.Environments`, `ClusterFacts.Environments`,
  `FeatureEnvironments`; раздельные списки фич для двух контроллеров.
- `make generate chart-gen`, правка `api/cluster/v1/openapi.yaml` (иначе упадёт
  `drift_test.go`), `make verify`.

### 4.2. Контракты (`docs/contracts/`)

- `cluster-api.md`: поле в register/heartbeat и его семантика «нет поля ≠ []»,
  фича, правило размещения.
- `agentrun-crd.md`: `spec.runtime.environments`, отказ preflight для
  неизвестного окружения.
- `agent-runtime.md`: строка `HALIPHRON_ENVIRONMENTS`, строка о точке
  монтирования `/opt/env/<name>` (RO), правило `PATH`, новый `reason`
  `EnvironmentMissing` (exit 30, class `config`). `runtime_test.go` парсит эти
  таблицы, поэтому таблицы и Go-константы меняются вместе.
- `docker-host.md`: окружения не поддерживаются; spec с ними отвергается.
- `run-store.md`: `clusters.environments`.

### 4.3. Backend

- `roleSpec.Environments []string` → `run.Role.Environments`. `PutRole`
  проверяет имена, отсутствие повторов и `≤ MaxEnvironments`.
- `backend/run/spec.go`: роль → `spec.Runtime.Environments`. Переопределения из
  запроса run'а (REST/MCP) на этом этапе нет.
- Миграция `0024_cluster_environments.sql`.
- `report.go`/`RecordHeartbeat`, регистрация — запись поля по семантике §3.3.
- `PlaceQueued`/`pickCluster` — фильтр; `lease.sql` — `$7`.
- REST `GET /clusters` и MCP `list_clusters` возвращают `environments`.
  `get_role`/`put_role` пропускают поле сами, потому что spec — это JSON.

### 4.4. Controller (k8s)

- `controller/config`: секция `environments`, валидация при старте (§3.2).
- Чарт: values → конфиг; RBAC `get;list;watch` на `persistentvolumeclaims`
  (маркер `+kubebuilder:rbac`, затем `make generate chart-gen`) — только для
  проверки готовности, без записи.
- Готовность: informer на PVC в namespace агентов; список готовых имён — в
  register и в каждом heartbeat.
- `launcher.Builder.Environments map[string]EnvironmentSource`.
  `volumeMounts`/`volumes`: том `env-<i>` (имя тома — по индексу, а не по имени
  окружения, потому что точка недопустима в имени тома),
  `persistentVolumeClaim{claimName, readOnly: true}` или
  `image{reference, pullPolicy}`; mount `ReadOnly: true` в `/opt/env/<name>`;
  pull-secrets образа добавляются к `imagePullSecrets` pod'а.
  `HALIPHRON_ENVIRONMENTS` — имена через запятую.
- Окружения нет в конфиге → `InvalidFieldError` (`spec.runtime.environments[i]`)
  → `RejectInvalidSpec` в `preflight`.
- `preflightJob`: если в ответе dry-run пропал том `image`, это
  `RejectInvalidSpec` с понятным сообщением «ImageVolume выключен в кластере».

### 4.5. Docker host

- Окружения не объявляет и `FeatureEnvironments` не шлёт, поэтому такие runs
  сюда не размещаются.
- `dockerhost/materialize`: spec с `environments` → `RejectInvalidSpec`
  (защита в глубину).

### 4.6. Образ (entrypoint)

- `config.go`: чтение `HALIPHRON_ENVIRONMENTS`, валидация `EnvironmentName`,
  иначе exit 30 `MalformedConfiguration`.
- Ранняя проверка, до clone: каждый `/opt/env/<name>` существует, это
  непустой каталог. Иначе exit 30 `EnvironmentMissing`. Это ловит молча
  выброшенный ImageVolume и пустой PVC.
- `baseEnv`: дописать `…/bin` существующих каталогов в конец `PATH`.
  `HALIPHRON_ENV_DIR=/opt/env` — агенту для ориентира.
- `git.go`: без изменений; тест, что `PATH` git-команд не содержит `/opt/env`.
- Системный промпт (`systemPrompt`): одна строка вида «Toolchains available
  read-only: go-1.24 at /opt/env/go-1.24 (on PATH)». Каталоги RO: агент не
  должен пытаться туда ставить пакеты.

### 4.7. Фейки

- `fake/controller/materialize.go`: те же тома и env, тот же отказ на
  неизвестное окружение.
- `fake/backend`: фильтр размещения и фича в lease. Фейк — поставляемый
  артефакт, ему нельзя быть мягче настоящей стороны.

### 4.8. UI

- `RolesPage`: поле «Окружения» — мультиселект с подсказками из объединения
  `environments` активных кластеров, плюс свободный ввод (кластер может быть
  офлайн). Если имя не объявил ни один активный кластер — предупреждение.
- `ClustersPage`: список окружений кластера.
- `RunDetailPage`: окружения из спеки. Для `Queued` без кластера — «ждёт
  кластер с окружениями …».

### 4.9. Тесты

| Набор | Что |
|---|---|
| `api` | `EnvironmentName`: допустимые и отвергнутые имена (`..`, `/`, заглавные, 64 символа) |
| `test/contract` | drift OpenAPI↔CRD; таблицы `agent-runtime.md` ↔ константы |
| `test/store` | `pickCluster` с окружениями и без; heartbeat: нет поля → не меняется, `[]` → очищается; `lease.sql` без фичи не отдаёт |
| `test/backend` | `PutRole` отвергает плохие имена/повторы/>8; admission переносит в спеку; run ждёт, пока кластер не объявит окружение |
| `controller/...` | Job: RO-mount, `readOnly` у PVC, источник image, pull secrets, env; неизвестное окружение → rejection; конфиг: `image` без `imageVolumes` → ошибка старта |
| `test/controller` (envtest) | готовность PVC (статус `Bound` выставляется вручную — в envtest нет PV-контроллера) → heartbeat |
| `image/...` | `PATH` дописан в конец и в порядке роли; нет каталога → exit 30 `EnvironmentMissing`; git-команды без `/opt/env` |
| `dockerhost/...` | spec с окружениями → отказ; фича не объявлена |

Ручная проверка на тестовом кластере: роль с `go-1.24` (PVC) и `terraform-1.9`
(image), промпт «выполни `go version` и `terraform version`».

### 4.10. Порядок PR

1. Спайк §4.0.
2. `api` + контракты + генерация.
3. backend (роль, admission, миграция, heartbeat, размещение, lease, REST/MCP).
4. controller + чарт + docker host (отказ).
5. entrypoint.
6. фейки.
7. UI + CHANGELOG + reference-доки по полю роли.

Шаги 3–5 можно делать параллельно после шага 2.

## 5. Этап 2 — подготовка окружений (вручную, документация и примеры)

Оператор готовит том сам; платформа задаёт формат и даёт рецепты.

### 5.1. Соглашение о раскладке

```
/opt/env/go-1.24/
  bin/            ← в PATH; симлинки или бинарники
    go -> ../go/bin/go
    gofmt -> ../go/bin/gofmt
  go/             ← сам тулчейн, как распакован
  haliphron-env.json   ← опционально, §5.2
```

- Только перемещаемые (relocatable) тулчейны: Go, JDK, node находят свой home
  от бинарника через симлинк; python — сборки python-build-standalone.
- Права `a+rX` на всё; владелец не важен (pod — uid 1000, kubelet RO-том не
  chown'ит). Без setuid.
- **Никаких секретов**: том читает недоверенный агент.
- Кэши (`GOCACHE`, `GOMODCACHE`, `~/.m2`, npm) — в `$HOME` (emptyDir), не в
  окружении: оно RO. Если нужен прогретый кэш модулей, его кладут в окружение
  как read-only-источник (например, `GOFLAGS=-mod=mod` + `GOPROXY=file://…`).
  Это продвинутый рецепт.

### 5.2. Манифест окружения `haliphron-env.json` (код в entrypoint)

`bin/` хватает не всегда: `JAVA_HOME`, `GOROOT` для нестандартной раскладки,
второй каталог в `PATH`. Переменные можно задать и в `env` роли — он доходит до
агента (§2), — но тогда роль знает раскладку тома. Манифест нужен, только если
хотим, чтобы окружение описывало себя само:

```json
{
  "description": "Go 1.24.3, linux/amd64",
  "path": ["bin", "go/bin"],
  "env": { "GOROOT": "${ENV_ROOT}/go", "GOTOOLCHAIN": "local" }
}
```

- `path` — относительные пути внутри окружения; `..` и абсолютные отвергаются.
- `env` — имена проверяются тем же правилом, что `AgentEnvName`, плюс запрет на
  `PATH`, `HOME`, `TMPDIR`, `XDG_*`, `HALIPHRON_*`, `GIT_*` и всё, что
  выставляет `baseEnv`. `${ENV_ROOT}` — единственная подстановка.
- Два окружения задают одну переменную → exit 30 (порядок не должен решать
  молча).
- Нет файла → поведение этапа 1 (`bin/`). Битый файл → exit 30
  `MalformedEnvironment`.
- `description` попадает в строку системного промпта.

Тесты в `image/...`; строки в `agent-runtime.md`.

### 5.3. Рецепты (how-to + `deploy/examples/environments/`)

**Источник PVC:**

1. PVC `ReadWriteMany` (или `ReadOnlyMany` после наполнения) в namespace агентов.
2. Job-наполнитель: тот же PVC смонтирован RW, образ с нужным тулчейном
   (`golang:1.24`), скрипт `cp -a /usr/local/go /env/go && mkdir /env/bin && ln
   -s …` + `chmod -R a+rX /env` + манифест. Job запускается под PSA
   `restricted`, uid 1000 — и для наполнителя тоже.
3. Строка в `environments.items` values, `helm upgrade`.
4. Проверка: окружение появилось у кластера в UI; пробный run.

Примеры: `go`, `node` (свой node в `bin/` не помешает CLI агента — §3.5),
`terraform`+`kubectl`+`helm` одним томом.

**Источник image:**

```dockerfile
FROM golang:1.24 AS src
FROM scratch
COPY --from=src /usr/local/go /go
COPY bin/ /bin/            # симлинки ../go/bin/*
COPY haliphron-env.json /
```

Сборка и push в свой registry, в values — ссылка **по digest**.

### 5.4. Жизненный цикл (explanation-док)

- Окружение неизменяемо. Обновление — новое имя (`go-1.24.4`) → роль
  переключается на него → старый том удаляется, когда на нём нет живых runs
  (`kubectl get agentrun` по спеке).
- Почему RO, почему не в образе агента, почему имя в роли, а источник в
  кластере, почему инструменты образа выигрывают в `PATH`.

### 5.5. Документы

- `docs/how-to/prepare-agent-environment.md` (PVC и image).
- `docs/reference/`: поле `environments` роли, values чарта, раскладка,
  манифест.
- `docs/explanation/agent-environments.md`.
- `deploy/README.md`: требования к хранилищу (RWX/ROX) и ImageVolume.

## 6. Риски

| Риск | Что делаем |
|---|---|
| ImageVolume выключен или не допущен PSA | Спайк §4.0; `imageVolumes` — явное включение; проверка в dry-run; `EnvironmentMissing` в entrypoint как последняя сеть |
| В кластере нет RWX/ROX, только RWO | Сообщаем с предупреждением; на мультинодовом кластере pod'ы на чужих нодах зависнут в `ContainerCreating` → в how-to: использовать image |
| Тулчейн с NFS медленный | Это задача оператора; в how-to — рекомендация image (кэшируется на ноде как слой) |
| Окружение поменяли на месте | Соглашение о неизменяемости + версионные имена; pin по digest у image |
| Run навсегда в `Queued`, потому что окружение нигде не объявлено | Предупреждение в редакторе роли, причина в карточке run'а |
| Откат контроллера оставил устаревший список | `FeatureEnvironments` в `lease.sql` |

## 7. Попутные находки

- `role.clusterSelector` хранится и попадает в `run.Role`, но `pickCluster` его
  не применяет. К окружениям не относится; стоит или реализовать, или убрать.

## 8. Вне плана: этап 3, Docker host

Имена и спека из этапа 1 подходят без изменений. В конфиге docker-host
контроллера: `name → каталог хоста`, bind-mount `ReadOnly`, объявление
готовых окружений, своя `FeatureEnvironments`. Отдельно — механизм скачивания
бинарников в каталог по описанию (URL + sha256), он же потом может наполнять
PVC в Kubernetes.
