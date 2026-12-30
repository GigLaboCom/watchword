# Логин из Claude Code

Upstream-токены живут у шлюза (см. [oauth.md](oauth.md)). Иногда шлюз не может
получить токен сам: логина ещё не было, IdP отозвал refresh-токен, истекла
SSO-сессия. Этот раздел про то, как шлюз сообщает об этом клиенту и как
пользователь запускает логин, не выходя из Claude Code.

Вариантов три, каждый настраивается для каждого сервера отдельно:

| Способ | Что видит пользователь | Ключ |
|---|---|---|
| **Шлюз — OAuth-сервер для Claude Code** | `! Needs authentication` в `claude mcp list`, кнопка Authenticate в `/mcp`, `claude mcp login <имя>`. В том же окне браузера проходит и логин в upstream. | `client_auth: oauth` |
| **Ошибка со ссылкой** | Текст ошибки с настоящей ссылкой `…/oauth/login/<secret>`: в `claude mcp list` (`✘ Failed to connect: …`) или в ответе инструмента. | `login_prompt: error` и запасной вариант остальных режимов |
| **URL elicitation** | Во время работы Claude Code предлагает открыть ссылку. После логина шлюз сообщает клиенту, что логин завершён. | `login_prompt: auto` или `elicitation` |

Секреты `client_credentials` и статические секреты логина не требуют, поэтому
всё ниже касается только OAuth-секретов с `grant: authorization_code`, на которые
ссылается сервер (в `url`, `headers`, `env` или `args`).

## Быстрый выбор

| Как подключён Claude Code | Рекомендация |
|---|---|
| HTTP по `127.0.0.1` / `localhost`: хост, Docker с опубликованным портом, SSH-туннель | `client_auth: oauth`. Логин целиком из Claude Code, токен Claude Code годится только для шлюза. |
| HTTP по имени в Docker-сети (`http://watchword-gw:3001`, devcontainer) | `login_prompt: auto` (по умолчанию) и [`login_base_url`](#login_base_url) с адресом, который открывается в браузере на хосте. `client_auth: oauth` здесь не работает, см. [ограничения](#ограничения-claude-code). |
| Нужен `local_token` (общая сеть, удалённый хост) | `client_auth: local_token` и `login_prompt: auto`. OAuth Claude Code при этом выключен: он несовместим со статическим `Authorization`. |
| stdio (`watchword-gateway stdio`) | `login_prompt: auto`. Ссылку обслуживает сам stdio-процесс, см. [stdio](#stdio). |

## Пример

<!-- config-example -->
```yaml
listen: "127.0.0.1:3001"
local_token: "${secret:gw_local}"         # для серверов без своего client_auth

client_oauth:
  key_file: "~/.config/watchword-gateway/client-oauth.key"
  access_token_ttl: "1h"
  refresh_token_ttl: "720h"

secrets:
  gw_local: {env: WATCHWORD_GW_LOCAL_TOKEN}
  watchword:
    oauth:
      server: watchword
      scopes: [watchword:read, watchword:write, offline_access]
  reports_api:
    oauth: {server: reports, scopes: [offline_access]}

servers:
  watchword:                     # логин из Claude Code: /mcp → Authenticate
    url: "https://watchword.example.com/mcp"
    headers: {Authorization: "Bearer ${secret:watchword}"}
    client_auth: oauth
  reports:                       # local_token; логин — ссылкой или elicitation
    url: "https://reports.example.com/mcp"
    headers: {Authorization: "Bearer ${secret:reports_api}"}
    login_prompt: auto
  reports_strict:                # тот же upstream, только текст ошибки со ссылкой
    url: "https://reports.example.com/mcp"
    headers: {Authorization: "Bearer ${secret:reports_api}"}
    client_auth: local_token
    login_prompt: error
```

```bash
# client_auth: oauth — без заголовка Authorization
claude mcp add --transport http watchword http://127.0.0.1:3001/mcp/watchword
# client_auth: local_token — с заголовком
claude mcp add --transport http reports http://127.0.0.1:3001/mcp/reports \
  --header 'Authorization: Bearer ${WATCHWORD_GW_LOCAL_TOKEN}'
```

## `client_auth`

Как клиент доказывает шлюзу, что ему можно на `/mcp/<имя>`.

| Значение | Что требуется от клиента |
|---|---|
| `none` | Ничего. По умолчанию, если не задан `local_token`. |
| `local_token` | `Authorization: Bearer <local_token>`. По умолчанию, если задан `local_token`. Без глобального `local_token` — ошибка конфига. |
| `oauth` | Access token, который выдал сам шлюз (см. ниже). Глобальный `local_token` для этого сервера не проверяется. |

### `client_auth: oauth`

Шлюз ведёт себя как OAuth-защищённый MCP-сервер со своим authorization server.
Claude Code проходит обычный MCP OAuth-поток, только против шлюза:

1. `initialize` без токена → `401` с
   `WWW-Authenticate: Bearer resource_metadata="http://127.0.0.1:3001/.well-known/oauth-protected-resource/mcp/watchword"`.
   В `claude mcp list` сервер помечен `! Needs authentication`.
2. Claude Code читает metadata (RFC 9728, RFC 8414) и регистрируется
   (RFC 7591). Регистрация ничего не хранит: `client_id` — подписанная запись с
   redirect URI клиента.
3. Пользователь нажимает Authenticate в `/mcp` или запускает
   `claude mcp login watchword` (`--no-browser` печатает ссылку). Браузер
   открывает `GET /oauth/client/authorize`.
4. Если upstream-логин нужен, шлюз прямо из этого запроса перенаправляет браузер
   к IdP upstream. После `/oauth/callback` браузер возвращается в шлюз. Если
   секретов несколько, они проходят по очереди. Если логин не нужен, шаг
   пропускается и браузер сразу уходит обратно.
5. Шлюз отправляет код на loopback-redirect Claude Code, тот меняет его на
   access и refresh token шлюза (PKCE S256 обязателен).

Дальше:

- **Claude Code хранит только токен шлюза.** Он подписан ключом из
  `client_oauth.key_file`, привязан к одному серверу (`/mcp/watchword`) и вне
  шлюза бесполезен. Upstream-токены по-прежнему лежат в `token_store` шлюза.
- **Refresh у Claude Code** — обычный `refresh_token` grant к шлюзу. Шлюз выдаёт
  новые токены, только если upstream-логин в порядке.
- **Upstream-логин пропал посреди работы.** Шлюз отвечает `401` с
  `error="invalid_token"`. Claude Code пробует refresh, получает `invalid_grant`
  (`upstream login required …`) и снова показывает `! Needs authentication`.
  Повторный Authenticate проведёт через логин upstream (шаг 4).
- **Выход:** `claude mcp logout watchword` удаляет токен шлюза у Claude Code.
  Upstream-токены остаются у шлюза. Чтобы забыть их, удалите `token_store`.
- **Отозвать все токены шлюза** у всех клиентов: удалите `client_oauth.key_file`
  и перезапустите шлюз. Клиенты снова пройдут регистрацию и логин. Если
  upstream-логин свежий, они пройдут это без участия IdP.

Ключ подписи создаётся при первом использовании: 32 случайных байта в hex, файл
0600, папка 0700. Пока ключ не меняется, токены переживают перезапуск шлюза.

## `login_prompt`

Что делать, если upstream-логин нужен, а клиент уже прошёл `client_auth`.

| Значение | При подключении (`initialize`) | Во время сессии |
|---|---|---|
| `auto` (по умолчанию) | `client_auth: oauth` → `401`-challenge; иначе — ошибка со ссылкой | клиент умеет URL elicitation → elicitation; иначе `client_auth: oauth` → `401`-challenge; иначе — ошибка со ссылкой |
| `elicitation` | `client_auth: oauth` → `401`-challenge; иначе — ошибка со ссылкой | клиент умеет URL elicitation → elicitation; иначе — ошибка со ссылкой |
| `challenge` | `401`-challenge | `401`-challenge. Только с `client_auth: oauth`. |
| `error` | ошибка со ссылкой | ошибка со ссылкой |

Во всех режимах шлюз не открывает сессию upstream, пока логина нет. Запросы
текущей сессии во время ожидания не уходят в upstream, уведомления уходят.

`elicitation` отличается от `auto` одним: посреди сессии он не отвечает `401`.
Это полезно, если клиент на `401` посреди сессии реагирует хуже, чем на ошибку.

### Ошибка со ссылкой

JSON-RPC ошибка `-32000` (HTTP 200) с текстом:

```
The MCP server "reports" needs you to log in (OAuth secret "reports_api": refresh token rejected (…)). To log in, open http://127.0.0.1:3001/oauth/login/reports_api in a browser (or run `watchword-gateway login reports_api`), then retry.
```

При подключении Claude Code показывает этот текст в `claude mcp list`
(`✘ Failed to connect: …`) и в строке `Issue:` у `claude mcp get <имя>`. После
логина достаточно переподключиться: `/mcp` → Reconnect. Посреди сессии текст
приходит как ошибка вызова инструмента, и модель обычно пересказывает его
пользователю.

### URL elicitation

Механизм MCP 2025-11-25. Шлюз использует его, только если клиент объявил
`capabilities.elicitation.url` в `initialize`.

1. Запрос посреди сессии получает ошибку `-32042`:
   ```json
   {"jsonrpc":"2.0","id":7,"error":{"code":-32042,
     "message":"URL elicitation required: The MCP server \"reports\" needs you to log in …",
     "data":{"elicitations":[{"mode":"url","elicitationId":"…",
       "url":"http://127.0.0.1:3001/oauth/login/reports_api",
       "message":"Log in to \"reports\" for watchword-gateway (OAuth secret \"reports_api\")."}]}}}
   ```
2. Клиент предлагает пользователю открыть ссылку.
3. Когда логин завершён (по этой ссылке, через `watchword-gateway login` или в
   другой сессии), шлюз отправляет `notifications/elicitation/complete` с тем же
   `elicitationId`: в SSE-поток `GET /mcp`, а если его нет — вместе с ответом на
   следующий запрос. Клиент повторяет запрос.

Один `elicitationId` на пару «сессия + секрет»: повторные запросы до логина
получают ту же ссылку и тот же id. Ожидание длится 15 минут. Если сессия
закрылась, ожидание прекращается.

## `login_base_url`

Базовый адрес ссылок `…/oauth/login/<secret>` в сообщениях HTTP-фронтенда. По
умолчанию — `public_base_url`.

Ссылку открывает браузер пользователя, а `public_base_url` выбран для Bash
модели. Обычно это один адрес, но в devcontainer они разные:

```yaml
public_base_url: "http://watchword-gw:3001"   # для модели в контейнере dev
login_base_url: "http://127.0.0.1:3001"       # для браузера на хосте
```

Порт `3001` для этого должен быть опубликован на `127.0.0.1` хоста, а
`redirect_uri` OAuth-секрета должен вести туда же
(`http://127.0.0.1:3001/oauth/callback`). Хост из `login_base_url`
автоматически попадает в допустимые значения `Host`.

## stdio

У `watchword-gateway stdio` нет постоянного HTTP-порта, поэтому:

- `client_auth` не применяется: процесс запускает сам клиент;
- `401`-challenge невозможен: `challenge` работает как `error`;
- **при подключении**, если шлюз уже запоминал инструменты этого сервера, сессия
  открывается и без логина. Ссылку клиент получит при первом вызове инструмента
  (см. [старт без связи](deployment.md#старт-без-связи-с-сервером));
- **при самом первом подключении** ошибка содержит команду `watchword-gateway login …`.
  Ссылку она содержит, только если адрес `redirect_uri` уже кто-то слушает
  (например, запущенный `serve`): клиент обычно завершает процесс сразу после
  неудачного `initialize`, и ссылка, которую обслуживал бы этот процесс, умерла
  бы вместе с ним;
- **во время сессии** процесс на 15 минут сам начинает слушать адрес
  `redirect_uri` (loopback, по умолчанию `127.0.0.1:3001`) и отдаёт ссылку
  `http://127.0.0.1:3001/oauth/login/<secret>` — через elicitation или в тексте
  ошибки. Если порт занят `serve`, ссылка та же, а логин обслуживает `serve`.
  Токены у них общие через `token_store`.

## Ограничения Claude Code

По документации Claude Code (code.claude.com):

- **Токен-эндпоинт только по HTTPS или loopback.** Claude Code отправляет креды
  на token endpoint, только если он на HTTPS или на `localhost`, `*.localhost`,
  `127.0.0.1`, `::1`. Поэтому `client_auth: oauth` работает при подключении по
  `http://127.0.0.1:3001`, но не по `http://watchword-gw:3001`. Для devcontainer
  используйте `login_prompt` и `login_base_url`.
- **Статический `Authorization` отключает OAuth.** Если в `claude mcp add`
  передан `--header 'Authorization: …'`, Claude Code не запускает OAuth-поток.
  Для серверов с `client_auth: oauth` заголовок не передавайте.
- **Порт redirect у Claude Code случайный**, если не задан `--callback-port`.
  Шлюз принимает любой порт loopback-redirect (RFC 8252), так что
  `--callback-port` не нужен.
- **URL elicitation** Claude Code поддерживает для серверов MCP 2025-11-25
  (v2.1.287+). Как именно он обрабатывает ошибку `-32042`, в документации не
  описано. Если клиент её не поймёт, он покажет текст ошибки, а в нём та же
  ссылка.
- **Версию протокола выбирает upstream.** Шлюз пересылает `initialize` в
  upstream как есть, поэтому согласованная версия — та, что выбрал upstream.
  Если клиент на старой версии игнорирует elicitation, задайте
  `login_prompt: error`.

## Безопасность

- `client_auth: oauth` **не изолирует шлюз от других локальных процессов.**
  Любой процесс, который достаёт до порта шлюза, может сам пройти регистрацию и
  авторизацию. Если upstream-логин свежий, участие пользователя не нужно. Режим
  решает задачу удобства (логин из Claude Code) и не даёт токену Claude Code
  работать в обход шлюза. Для изоляции от Bash модели и чужих контейнеров
  используйте `local_token` и [`permissions.deny`](claude-code.md#закрыть-модели-доступ-к-шлюзу).
- Redirect URI клиентов — только loopback (`localhost`, `127.0.0.1`, `::1`),
  если хост не добавлен в `client_oauth.redirect_hosts`.
- `POST /oauth/client/register` и `POST /oauth/client/token` проверяют `Origin`
  (как `/mcp`). Регистрация требует `Content-Type: application/json`, поэтому
  сайт в браузере не может зарегистрировать клиента без CORS preflight.
- Коды авторизации одноразовые, живут 2 минуты и привязаны к `client_id`,
  `redirect_uri` и PKCE.
- `client_oauth.key_file` даёт право выпускать токены шлюза. Храните его рядом с
  `token_store`, вне репозитория и вне контейнера с Claude Code.

Подробнее — в [security.md](security.md#токены-шлюза-для-клиентов).
