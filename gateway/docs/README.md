# Документация watchword-gateway

`watchword-gateway` — локальный MCP-шлюз. Claude Code (или другой MCP-клиент)
подключается к нему по `127.0.0.1`, по имени в Docker-сети или запускает его как
stdio-процесс. Шлюз сам ходит к настоящим MCP-серверам и подставляет креды на
выходе. Токены, refresh-токены и presigned S3 URL остаются у шлюза: в конфиг
Claude Code и в транскрипт модели они не попадают.

## С чего начать

| Задача | Куда смотреть |
|---|---|
| Запустить в первый раз и подключить Claude Code | [Быстрый старт](getting-started.md) |
| Выбрать вариант развёртывания: хост, Docker, devcontainer, удалённый хост, stdio | [Развёртывание и проброс](deployment.md) |
| Подключить к серверу с OAuth 2, чтобы refresh делал шлюз | [OAuth 2](oauth.md) |
| Логиниться в upstream из Claude Code (`/mcp` → Authenticate, ссылка, elicitation) | [Логин из Claude Code](client-login.md) |
| Поставить перед шлюзом локальный stdio-сервер (GitHub и т. п.) | [stdio-серверы](stdio-servers.md) |
| Найти опцию конфига | [Справочник конфигурации](configuration.md) |
| Что-то не работает | [Диагностика](troubleshooting.md) |

## Все разделы

- [Быстрый старт](getting-started.md): сборка, первый конфиг, `check`, `serve`,
  подключение Claude Code.
- [Справочник конфигурации](configuration.md): все ключи, значения по умолчанию,
  шаблоны `${secret:…}` и `${env:…}`, источники секретов.
- [Развёртывание и проброс](deployment.md): хост (launchd, systemd), Docker,
  devcontainer, SSH и Kubernetes, stdio. На каком адресе слушать и какой адрес
  отдавать модели.
- [Настройка Claude Code](claude-code.md): `claude mcp add`, `.mcp.json`,
  песочница Bash, защита конфига шлюза от модели, что значит `✔ Connected`.
- [OAuth 2](oauth.md): discovery, регистрация клиента, способы логина, refresh и
  ротация, хранилище токенов, особенности Auth0 и Keycloak.
- [Логин из Claude Code](client-login.md): `client_auth` (шлюз как OAuth-сервер
  для Claude Code), `login_prompt` (401-challenge, URL elicitation, ошибка со
  ссылкой), `login_base_url`, ограничения Claude Code.
- [stdio-серверы](stdio-servers.md): секреты через env, наследуемые переменные,
  жизненный цикл процессов.
- [Файловые ссылки](files.md): что видит модель, режимы `files.mode`, лимиты и
  срок жизни ссылок.
- [Безопасность](security.md): от чего шлюз защищает и от чего нет, чек-лист.
- [CLI и HTTP API](reference.md): команды, флаги, переменные окружения,
  эндпоинты, коды ответов.
- [Диагностика](troubleshooting.md): симптом → причина → решение.
- [Дизайн](design.md): почему шлюз устроен именно так и какие есть альтернативы.

Все опции с комментариями собраны в [`../config.example.yaml`](../config.example.yaml),
а готовые конфиги под каждый сценарий лежат в [`../examples/`](../examples/).
