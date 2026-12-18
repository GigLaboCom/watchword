# Справочник конфигурации

Конфиг — один YAML-файл. Полный пример с комментариями —
[`../config.example.yaml`](../config.example.yaml), готовые конфиги под
сценарии — [`../examples/`](../examples/).

- [Полный пример](#полный-пример)
- [Как шлюз читает конфиг](#как-шлюз-читает-конфиг)
- [Шаблоны](#шаблоны)
- [Верхний уровень](#верхний-уровень)
- [servers](#servers)
- [files](#files)
- [secrets](#secrets)

## Полный пример

Один шлюз на команду разработки обслуживает пять серверов:

- **watchword** — Watchword с OAuth: вход один раз, refresh делает шлюз, файловые
  ссылки подменяются;
- **reports** — HTTP-сервер с сервисным OAuth-аккаунтом (`client_credentials`);
- **internal** — HTTP-сервер со статическим токеном из Keychain;
- **github** — stdio-сервер GitHub с токеном из 1Password;
- **shared_fs** — stdio-сервер файловой системы без секретов, с урезанным окружением.

Пример проходит ту же проверку, что и конфиг при старте шлюза (тест
`TestDocsConfigExamples`).

<!-- config-example -->
```yaml
# ── Сеть и адреса ────────────────────────────────────────────────────────────
listen: "127.0.0.1:3001"                  # только loopback
public_base_url: "http://127.0.0.1:3001"  # куда ведут файловые ссылки для модели
allowed_hosts: ["watchword-gw"]           # шлюз доступен и по имени в Docker-сети
local_token: "${secret:gw_local}"         # Claude Code шлёт его в Authorization

# ── Сессии и лимиты ─────────────────────────────────────────────────────────
session_idle_ttl: "1h"
max_request_bytes: 33554432               # 32 MiB на один MCP-запрос
default_server: watchword                 # что отдаётся на /mcp без имени

log:
  level: info
  format: json

stdio:                                    # для `watchword-gateway stdio`
  files_listen: "127.0.0.1:0"

# ── Секреты: по одному источнику на каждый ─────────────────────────────────
secrets:
  # OAuth 2, личный аккаунт. Один раз: watchword-gateway login watchword
  watchword:
    oauth:
      server: watchword                   # discovery по RFC 9728 от URL сервера
      scopes: ["offline_access", "watchword:read", "watchword:write"]
      refresh_skew: "2m"

  # OAuth 2, сервисный аккаунт: без логина и без refresh-токена
  reports_api:
    oauth:
      grant: client_credentials
      issuer: "https://auth.example.com/"
      client_id: "reports-mcp"
      client_secret: "${secret:reports_client_secret}"
      audience: "https://reports.example.com"
  reports_client_secret:
    file: /run/secrets/reports_client_secret   # перечитывается при каждом использовании

  # Keychain macOS; кэш до первого 401 от upstream
  internal_token:
    command: "security find-generic-password -s internal-mcp -w"

  # 1Password CLI; список — запуск без shell; кэш на час
  github_pat:
    command: ["op", "read", "op://Dev/github/mcp-token"]
    cache: "1h"

  # Локальный токен между Claude Code и шлюзом
  gw_local:
    env: WATCHWORD_GW_LOCAL_TOKEN

# ── Серверы: каждый доступен по /mcp/<имя> ──────────────────────────────────
servers:
  watchword:                              # type: http (есть url)
    url: "https://watchword.example.com/mcp"
    headers:
      Authorization: "Bearer ${secret:watchword}"
    files:
      rewrite: true                       # presigned S3 → http://127.0.0.1:3001/f/<id>
      mode: auto                          # direct | upstream_proxy | auto
      link_ttl: "10m"
      max_spool_bytes: 536870912          # 512 MiB для загрузок без Content-Length
    max_sessions: 8

  reports:
    url: "https://reports.example.com/mcp"
    headers:
      Authorization: "Bearer ${secret:reports_api}"
      X-Team: "${env:TEAM_NAME}"          # переменная окружения шлюза
    tool_descriptions:                    # что увидит модель вместо описания upstream
      run_report: "Run a saved report by name and return it as CSV."

  internal:
    url: "https://mcp.internal.example.com/${env:MCP_ENV}/mcp"
    headers:
      Authorization: "Token ${secret:internal_token}"

  github:                                 # type: stdio (есть command)
    command: npx
    args: ["-y", "@modelcontextprotocol/server-github"]
    env:
      GITHUB_PERSONAL_ACCESS_TOKEN: "${secret:github_pat}"
    max_sessions: 4                       # не больше 4 процессов одновременно

  shared_fs:
    command: npx
    args: ["-y", "@modelcontextprotocol/server-filesystem", "${env:HOME}/shared"]
    env_passthrough: [PATH, HOME]         # больше ничего из окружения шлюза
    dir: "/tmp"
```

Подключение в Claude Code, по записи на сервер:

```bash
for s in watchword reports internal github shared_fs; do
  claude mcp add --transport http "$s" "http://127.0.0.1:3001/mcp/$s" \
    --header 'Authorization: Bearer ${WATCHWORD_GW_LOCAL_TOKEN}'
done
```

| Что показано | Раздел |
|---|---|
| `listen`, `public_base_url`, `allowed_hosts`, `local_token`, лимиты, лог | [Верхний уровень](#верхний-уровень) |
| `${secret:…}`, `${env:…}` в `url`, `headers`, `args`, `client_secret`, `local_token` | [Шаблоны](#шаблоны) |
| `oauth` (оба `grant`), `file`, `command` строкой и списком, `cache`, `env` | [secrets](#secrets), [oauth.md](oauth.md) |
| HTTP- и stdio-серверы, `max_sessions`, `tool_descriptions`, `env_passthrough`, `dir` | [servers](#servers), [stdio-servers.md](stdio-servers.md) |
| `files.*` | [files](#files), [files.md](files.md) |

Минимальные конфиги под конкретные варианты развёртывания лежат в
[`../examples/`](../examples/), а все ключи с комментариями — в
[`../config.example.yaml`](../config.example.yaml).

## Как шлюз читает конфиг

- Путь задаётся флагом `--config` или переменной `WATCHWORD_GW_CONFIG`.
- `--listen` / `WATCHWORD_GW_LISTEN` и `--public-base-url` /
  `WATCHWORD_GW_PUBLIC_BASE_URL` перекрывают значения из файла. Флаг важнее
  переменной окружения.
- **Неизвестный ключ — ошибка.** Опечатка вроде `public_base_ulr` не пройдёт молча.
- Весь конфиг проверяется при старте: типы серверов, ссылки на секреты, URL,
  параметры OAuth. С ошибкой шлюз не запустится. Тексты типичных ошибок — в
  [troubleshooting.md](troubleshooting.md#ошибки-при-старте).
- Сами секреты при старте не читаются. Шлюз берёт их при каждом запросе к upstream
  (см. [secrets](#secrets)), поэтому токен можно менять без перезапуска.

## Шаблоны

В части строковых значений можно ссылаться на секреты и переменные окружения:

| Шаблон | Значение |
|---|---|
| `${secret:NAME}` | секрет `NAME` из раздела `secrets` |
| `${env:NAME}` | переменная окружения процесса шлюза |

Где работают шаблоны:

- `servers.<name>.url`, `headers`, `env`, `args`;
- `local_token`;
- `secrets.<name>.oauth.client_secret`.

Если шаблон ссылается на неопределённый секрет, шлюз не запустится. А вот
незаданная переменная в `${env:NAME}` молча подставляется пустой строкой. Для
обязательных значений используйте `secrets: {x: {env: NAME}}`: такой секрет с
пустой переменной даёт явную ошибку.

## Верхний уровень

| Ключ | По умолчанию | Описание |
|---|---|---|
| `listen` | `127.0.0.1:3001` | Адрес, на котором принимает соединения `serve`. На хосте оставляйте loopback. На не-loopback адресе шлюз пишет предупреждение в лог. |
| `public_base_url` | `http://<listen>`, где `0.0.0.0` и `::` заменяются на `127.0.0.1` | Базовый URL файловых ссылок для модели. Должен открываться оттуда, где работает Bash модели. |
| `allowed_hosts` | — | Дополнительные значения заголовка `Host` (защита от DNS rebinding). `localhost`, `127.0.0.1`, `::1`, хост из `public_base_url` и хост из `listen` (кроме `0.0.0.0`) разрешены всегда. `"*"` отключает проверку. |
| `allowed_origins` | — | Значения `Origin`, которым разрешено ходить в `/mcp` и `/f/`. Запросы без `Origin` (CLI-клиенты) проходят всегда. `"*"` разрешает любые. |
| `local_token` | — | Если задан, клиент обязан слать `Authorization: Bearer <token>` на `/mcp`. Поддерживает шаблоны. См. [security.md](security.md#локальный-токен). |
| `session_idle_ttl` | `30m` | Сессия клиента закрывается после такого простоя. Проверка раз в минуту. |
| `max_request_bytes` | `67108864` (64 MiB) | Лимит тела одного MCP-запроса. `store_entry` может нести большой payload. |
| `default_server` | имя сервера, если он один | Сервер, который отдаётся на `/mcp` и в `stdio` без `--server`. |
| `log.level` | `info` | `debug`, `info`, `warn`, `error`. |
| `log.format` | `text` | `text` или `json`. Лог всегда идёт в stderr. |
| `stdio.files_listen` | `127.0.0.1:0` | В режиме `stdio`: адрес HTTP-листенера для файловых ссылок. `0` означает случайный порт. |
| `stdio.public_base_url` | `http://<фактический адрес files_listen>` | В режиме `stdio`: базовый URL файловых ссылок. |

Длительности пишутся строками в формате Go: `90s`, `15m`, `1h30m`.

## servers

Каждый ключ в `servers` — это upstream, доступный по `/mcp/<name>`. Имя может
состоять из латинских букв, цифр, `-` и `_`.

```yaml
servers:
  watchword:                 # HTTP upstream
    url: "https://watchword.example.com/mcp"
    headers:
      Authorization: "Bearer ${secret:watchword}"
  github:                    # stdio upstream
    command: npx
    args: ["-y", "@modelcontextprotocol/server-github"]
    env:
      GITHUB_PERSONAL_ACCESS_TOKEN: "${secret:github_pat}"
```

| Ключ | Тип | По умолчанию | Описание |
|---|---|---|---|
| `type` | `http` \| `stdio` | по наличию `url` или `command` | Можно не писать, если задан ровно один из `url` и `command`. |
| `url` | строка | — | Только `http`. Адрес Streamable HTTP эндпоинта (обычно `…/mcp`). Шаблоны разрешены. |
| `headers` | map | — | Только `http`. Заголовки каждого запроса к upstream; значения разворачиваются при каждом запросе. Заголовки клиента upstream не получает. |
| `command` | строка | — | Только `stdio`. Исполняемый файл, ищется в `PATH` шлюза. |
| `args` | список | — | Только `stdio`. Аргументы, шаблоны разрешены. |
| `env` | map | — | Только `stdio`. Переменные окружения процесса, шаблоны разрешены. |
| `env_passthrough` | список | `PATH`, `HOME`, `USER`, `LOGNAME`, `SHELL`, `TMPDIR`, `TZ`, `LANG`, `LC_ALL`, `LC_CTYPE`, прокси-переменные (`HTTP_PROXY` и др. в обоих регистрах), `NODE_EXTRA_CA_CERTS`, `SSL_CERT_FILE`, `SSL_CERT_DIR`, `REQUESTS_CA_BUNDLE` | Только `stdio`. Какие переменные процесс наследует от шлюза. Остальное окружение шлюза, в том числе его собственные секреты, не передаётся. Явный список заменяет значение по умолчанию целиком. |
| `dir` | путь | рабочая папка шлюза | Только `stdio`. Рабочая папка процесса. |
| `max_sessions` | число | `16` | Сколько сессий клиентов одновременно. Для `stdio` это и число процессов. Сверх лимита — HTTP 503. |
| `files` | объект | см. ниже | Подмена файловых ссылок Watchword. |
| `tool_descriptions` | map | — | Описания инструментов в `tools/list`, которые увидит модель. Перекрывают описания upstream. |

Подробно про stdio — в [stdio-servers.md](stdio-servers.md).

## files

Работает только для upstream, которые возвращают результаты в формате
`upload_file`/`download_file` Watchword. Как это выглядит для модели — в [files.md](files.md).

| Ключ | По умолчанию | Описание |
|---|---|---|
| `rewrite` | `false` | Заменять `upload_url`/`download_url` на `<public_base_url>/f/<id>`, удалять `proxy_url`/`proxy_upload_url` и переписывать `hint`. При `true` для `upload_file` и `download_file` автоматически ставятся описания без упоминания S3; `tool_descriptions` их перекрывает. |
| `mode` | `auto` | Куда шлюз отправляет байты: `direct` — только presigned URL; `upstream_proxy` — HMAC-прокси сервера (`/dl`, `/ul`), если он есть в ответе; `auto` — presigned URL, а скачивание при недоступном хранилище идёт через прокси сервера. |
| `link_ttl` | `15m` | Максимальный срок жизни локальной ссылки. Реальный срок — меньшее из этого значения и срока presigned URL. |
| `max_spool_bytes` | `1073741824` (1 GiB) | Лимит для загрузок без `Content-Length`: такие загрузки сначала пишутся во временный файл, потому что S3 требует длину. |

## secrets

У каждого секрета ровно один источник.

```yaml
secrets:
  from_env:     {env: WATCHWORD_TOKEN}
  from_file:    {file: /run/secrets/watchword_token}
  from_keychain:
    command: "security find-generic-password -s watchword-gw -w"
  from_1password:
    command: ["op", "read", "op://Dev/watchword/token"]
    cache: "1h"
  watchword:
    oauth: {server: watchword, scopes: [offline_access]}
```

| Источник | Когда читается | Замечания |
|---|---|---|
| `value` | — | Значение прямо в конфиге. Только для тестов. |
| `env` | при каждом использовании | Переменная окружения шлюза. Пустая или незаданная — ошибка. |
| `file` | при каждом использовании | Перевод строки в конце отбрасывается. Подходит для Docker и Kubernetes secrets, а также для файла, который обновляет внешний агент. Пустой файл — ошибка. |
| `command` | при первом использовании, затем из кэша | Строка выполняется через `/bin/sh -c`, список — напрямую. Таймаут 10 с. Значение — stdout без перевода строки в конце. При ошибке в сообщение попадают первые 200 символов stderr. |
| `oauth` | access token по необходимости, refresh сам | См. [oauth.md](oauth.md). |

`cache` (только для `command`):

- не задан (`0`) — результат хранится, пока upstream не ответит 401. После этого
  команда выполняется заново, и запрос повторяется один раз;
- задан — результат живёт указанное время, но 401 тоже сбрасывает кэш.

**Что происходит при 401 от upstream.** Шлюз сбрасывает кэш всех секретов, на
которые ссылаются `url` и `headers` этого сервера: команды выполняются заново,
OAuth-токены обновляются. Затем повторяет запрос один раз. Если upstream снова
отвечает 401, клиент получает ошибку JSON-RPC. `WWW-Authenticate` upstream до
клиента не доходит никогда.

`watchword-gateway check` печатает источник секрета, для `command` — саму
команду. Не передавайте секреты аргументами команды: берите их из Keychain,
1Password и подобных хранилищ.
