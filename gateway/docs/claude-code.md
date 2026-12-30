# Настройка Claude Code

## Подключение

HTTP — вариант для запущенного шлюза (хост, Docker, devcontainer, туннель):

```bash
claude mcp add --transport http watchword http://127.0.0.1:3001/mcp/watchword
```

stdio — Claude Code сам запускает шлюз на каждую сессию:

```bash
claude mcp add watchword -- watchword-gateway stdio --config /abs/path/config.yaml
# несколько серверов в одном конфиге — по записи на каждый:
claude mcp add github -- watchword-gateway stdio --config /abs/path/config.yaml --server github
# один сервер, без конфига:
claude mcp add watchword -- watchword-gateway stdio --url https://watchword.example.com/mcp --token-file ~/.config/watchword-gateway/token
```

Куда записывается настройка, задаёт `--scope`:

- `local` (по умолчанию) — только вы и только в этом проекте;
- `project` — файл `.mcp.json` в корне проекта, общий для команды через git;
- `user` — все ваши проекты.

В `.mcp.json` настройка выглядит так:

```json
{
  "mcpServers": {
    "watchword": {
      "type": "http",
      "url": "http://127.0.0.1:3001/mcp/watchword"
    },
    "github": {
      "command": "watchword-gateway",
      "args": ["stdio", "--config", "/abs/path/config.yaml", "--server", "github"]
    }
  }
}
```

В `.mcp.json` проекта нет ни токенов, ни внешних адресов, поэтому его можно
коммитить. У каждого разработчика свой шлюз со своими кредами.

### С локальным токеном

Если в шлюзе задан [`local_token`](security.md#локальный-токен), передайте его
заголовком. Claude Code подставляет `${VAR}` из своего окружения:

```bash
claude mcp add --transport http watchword http://127.0.0.1:3001/mcp/watchword \
  --header 'Authorization: Bearer ${WATCHWORD_GW_LOCAL_TOKEN}'
```

```json
{
  "mcpServers": {
    "watchword": {
      "type": "http",
      "url": "http://127.0.0.1:3001/mcp/watchword",
      "headers": { "Authorization": "Bearer ${WATCHWORD_GW_LOCAL_TOKEN}" }
    }
  }
}
```

### С OAuth шлюза

Если у сервера [`client_auth: oauth`](client-login.md#client_auth), заголовок не
нужен: Claude Code сам получит токен у шлюза.

```bash
claude mcp add --transport http watchword http://127.0.0.1:3001/mcp/watchword
claude mcp login watchword        # или в сессии: /mcp → watchword → Authenticate
```

Браузер откроет страницу шлюза. Если нужен логин в upstream, шлюз проведёт
через IdP upstream и вернёт браузер в Claude Code. Статический заголовок
`Authorization` для такого сервера не передавайте: с ним Claude Code OAuth не
запускает. Работает только при подключении по `127.0.0.1` или `localhost`, см.
[ограничения](client-login.md#ограничения-claude-code).

## Проверка

```bash
claude mcp list
# watchword: http://127.0.0.1:3001/mcp/watchword (HTTP) - ✔ Connected
# reports:   http://127.0.0.1:3001/mcp/reports (HTTP) - ! Needs authentication
```

`! Needs authentication` — сервер с `client_auth: oauth`, у Claude Code ещё нет
токена шлюза или upstream-логин пропал. `✘ Failed to connect: The MCP server "x"
needs you to log in …` — нужен логин в upstream, ссылка есть в тексте (см.
[client-login.md](client-login.md#ошибка-со-ссылкой)).

В сессии то же показывает `/mcp`.

**Что значит `✔ Connected`.** Только то, что Claude Code подключился к шлюзу.
Достижимость upstream, валидность токена и доступность S3 этот статус не
проверяет. Это делает `watchword-gateway check`, а потом — лог шлюза.

## Песочница Bash

Само MCP-соединение открывает процесс Claude Code, вне песочницы, так что для
`/mcp` настройки песочницы не нужны. Они нужны только для файловых ссылок
`/f/<id>`: их открывает `curl` из Bash модели.

| Где работает Claude Code | Что добавить в `.claude/settings.json` |
|---|---|
| macOS, шлюз на `127.0.0.1` (варианты A, B, E) | `{"sandbox": {"network": {"allowLocalBinding": true}}}` — на macOS песочница по умолчанию не пускает к localhost |
| Linux или devcontainer, шлюз по имени в Docker (C) | `{"sandbox": {"network": {"allowedDomains": ["watchword-gw"]}}}` — у каждой команды свой loopback, поэтому только DNS-имя |

Если файловые инструменты не нужны (`files.rewrite: false` или upstream не
Watchword), ничего добавлять не надо.

## Закрыть модели доступ к шлюзу

В варианте A шлюз и Bash модели работают под одним пользователем. Без
ограничений модель может прочитать конфиг шлюза и хранилище OAuth-токенов
(`cat`, Read). Запретите это:

```json
{
  "permissions": {
    "deny": [
      "Read(~/.config/watchword-gateway/**)",
      "Read(~/Library/Application Support/watchword-gateway/**)"
    ]
  }
}
```

Пути — расположение конфига и хранилище токенов по умолчанию на macOS (на Linux
это `~/.config/watchword-gateway/tokens/`). Если вы меняли `token_store`, добавьте
и его.

Проверьте, что запрет действует и для Bash: попросите модель выполнить
`cat <путь к token_store>`. Команда должна завершиться ошибкой.

Это смягчение, а не изоляция. Если нужна изоляция, держите шлюз в контейнере
(варианты B–D): тогда секретов на машине, где работает Bash модели, просто нет.

Если шлюз запускает stdio-серверы с секретами в env, эти процессы тоже работают
под вашим пользователем. Что это значит — в [security.md](security.md).

## Политика «только локальные MCP»

Администратор может ограничить MCP-серверы managed-политикой:

```json
{
  "allowedMcpServers": [
    { "serverUrl": "http://127.0.0.1:*/*" },
    { "serverUrl": "http://localhost:*/*" }
  ]
}
```

С шлюзом такая политика выполняется, но фактически шлюз становится точкой
выхода данных. Список его upstream и лог стоит согласовать с владельцем
политики. Для stdio-варианта правило задаётся по команде, а не по URL.

## OAuth Claude Code и upstream

Если upstream отвечает 401 с `WWW-Authenticate`, Claude Code сам начал бы
OAuth-авторизацию прямо к upstream, в обход шлюза. Шлюз такой ответ клиенту не
передаёт: он сам обновляет токен и повторяет запрос (см. [oauth.md](oauth.md)).

Claude Code видит 401 только от самого шлюза:

- `missing or wrong local token` — не совпал `local_token`;
- `WWW-Authenticate: Bearer resource_metadata="http://127.0.0.1:3001/.well-known/…"`
  — сервер с `client_auth: oauth`. OAuth-поток Claude Code идёт к шлюзу, а не к
  upstream. В браузере шлюз при необходимости проводит и через логин upstream.
  Claude Code получает только токен шлюза, upstream-токены остаются у шлюза.

Все способы запустить логин из Claude Code — в [client-login.md](client-login.md).
