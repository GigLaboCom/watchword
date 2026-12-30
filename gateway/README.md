# watchword-gateway

Локальный MCP-шлюз. Claude Code (или любой MCP-клиент) подключается только к
localhost, к имени в Docker-сети или запускает шлюз как stdio-процесс. Шлюз сам
ходит к настоящим MCP-серверам и подставляет креды на выходе.

```
Claude Code ── MCP ──────▶ 127.0.0.1:3001/mcp/watchword ─┐
Bash модели ── curl ─────▶ 127.0.0.1:3001/f/<id>          ├─ watchword-gateway ─┬▶ https://watchword…/mcp   + Authorization (static / command / OAuth с refresh)
Claude Code ── stdio ────▶ watchword-gateway stdio        ┘                     ├▶ S3 по presigned URL     (модель этих URL не видит)
                                                                                 └▶ локальные stdio-серверы + секреты в env
```

- **Креды не попадают в Claude Code.** Источники секретов: env, файл, команда
  (Keychain, 1Password, `gh auth token`) и OAuth 2.
- **OAuth refresh делает шлюз.** Логин нужен один раз. Дальше шлюз сам обновляет
  токены, сохраняет новый refresh-токен при ротации и делит хранилище токенов
  между процессами.
- **Логин из Claude Code.** Если upstream-логин нужен, шлюз может выступить
  OAuth-сервером для Claude Code (`/mcp` → Authenticate), предложить ссылку через
  URL elicitation или вернуть ошибку со ссылкой. Выбирается для каждого сервера.
- **Presigned S3 URL Watchword заменяются** на локальные ссылки `/f/<id>`, а байты
  файла шлюз передаёт сам.
- **stdio в обе стороны.** Клиент может запускать шлюз как stdio-процесс, а шлюз
  может запускать локальные stdio-серверы и передавать им секреты через env.
- **stdio-режим переживает недоступный сервер.** Если Watchword не отвечает при
  старте, Claude Code всё равно видит инструменты, а шлюз подключается при первом
  вызове.
- **Перезапуск upstream клиент не замечает.** Шлюз повторяет `initialize` и запрос.
- **Защита от чужих запросов.** Проверяются `Host` и `Origin`, POST принимается
  только с `Content-Type: application/json`, можно включить `local_token`.

## Быстрый старт

```bash
go build -o ~/.local/bin/watchword-gateway ./gateway/cmd/watchword-gateway   # из корня репозитория
watchword-gateway check --config gateway/examples/host.yaml
watchword-gateway serve --config gateway/examples/host.yaml

claude mcp add --transport http watchword http://127.0.0.1:3001/mcp/watchword
claude mcp list   # watchword: http://127.0.0.1:3001/mcp/watchword (HTTP) - ✔ Connected
```

Без демона, порта и конфига — Claude Code сам запускает процесс, а тот идёт на
адрес Watchword (подходит и для контейнера вместо `host.docker.internal`):

```bash
claude mcp add watchword -- watchword-gateway stdio \
  --url https://watchword.example.com/mcp --token-file ~/.config/watchword-gateway/token
```

Пошагово — в [docs/getting-started.md](docs/getting-started.md).

## Документация

| Раздел | О чём |
|---|---|
| [Быстрый старт](docs/getting-started.md) | сборка, первый конфиг, подключение Claude Code |
| [Справочник конфигурации](docs/configuration.md) | все ключи, полный пример, шаблоны, источники секретов |
| [Развёртывание и проброс](docs/deployment.md) | хост (launchd, systemd), Docker, devcontainer, SSH и Kubernetes, stdio |
| [Настройка Claude Code](docs/claude-code.md) | `claude mcp add`, `.mcp.json`, песочница, защита конфига шлюза |
| [OAuth 2](docs/oauth.md) | discovery, логин, refresh и ротация, Auth0, Keycloak |
| [Логин из Claude Code](docs/client-login.md) | шлюз как OAuth-сервер для Claude Code, URL elicitation, ошибка со ссылкой |
| [stdio-серверы](docs/stdio-servers.md) | секреты через env, жизненный цикл процессов |
| [Файловые ссылки](docs/files.md) | что видит модель, режимы, лимиты |
| [Безопасность](docs/security.md) | модель угроз, чек-лист |
| [CLI и HTTP API](docs/reference.md) | команды, флаги, эндпоинты, коды ответов |
| [Диагностика](docs/troubleshooting.md) | симптом → причина → решение |
| [Дизайн](docs/design.md) | почему так и какие есть альтернативы |

Все опции с комментариями — в [`config.example.yaml`](config.example.yaml),
готовые конфиги под сценарии — в [`examples/`](examples/), для Docker —
[`Dockerfile`](Dockerfile) и [`docker-compose.yml`](docker-compose.yml).

## Разработка

```bash
go test -race ./gateway/...
```

Что поднимают тесты:

- настоящий MCP-сервер mcp-go с инструментами в формате Watchword;
- поддельный S3;
- поддельный OAuth-сервер: discovery, динамическая регистрация, PKCE, ротация refresh;
- stdio-сервер — это тот же тестовый бинарник.

Для них нужны локальные порты: в песочнице Claude Code — `allowLocalBinding`.
Тесты также проверяют примеры конфигов в `docs/` и `examples/` и ссылки между
страницами доки (`TestDocsConfigExamples`, `TestExampleConfigsParse`, `TestDocsLinks`).

Где что лежит:

- `upstream_http.go`, `upstream_stdio.go` — соединения с серверами;
- `session.go` — маршрутизация и порядок сообщений;
- `gateway.go` — HTTP- и stdio-фронтенды;
- `offline.go` — старт `stdio` без upstream;
- `hide_address.go` — убирает адрес сервера из ошибок для клиента;
- `quick.go` — запуск с `--url` вместо конфига;
- `rewrite.go`, `files.go` — файловые ссылки;
- `secrets.go`, `oauth.go`, `oauth_flow.go` — креды.
