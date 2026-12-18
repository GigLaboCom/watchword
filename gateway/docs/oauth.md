# OAuth 2

Шлюз работает OAuth-клиентом upstream. Логин делается один раз, после этого
шлюз сам хранит refresh-токен и обновляет access token. Claude Code не видит ни
токенов, ни OAuth-запросов: для него это обычный локальный сервер без авторизации.

```
login (один раз) ──▶ token_store (refresh + access, 0600)
                          │
запрос к upstream ──▶ access token свежий? ── да ──▶ Authorization: Bearer …
                          │ нет / upstream ответил 401
                          ▼
                   refresh под файловой блокировкой ──▶ новый токен в token_store ──▶ повтор запроса
```

## Минимальный конфиг

Для Watchword с настроенным `auth.resource_metadata` достаточно указать сервер,
всё остальное шлюз найдёт сам:

<!-- config-example -->
```yaml
secrets:
  watchword:
    oauth:
      server: watchword
      scopes: ["offline_access", "watchword:read", "watchword:write"]

servers:
  watchword:
    url: "https://watchword.example.com/mcp"
    headers:
      Authorization: "Bearer ${secret:watchword}"
```

```bash
watchword-gateway login watchword     # один раз, откроется ссылка для браузера
watchword-gateway check               # secret watchword  oauth: logged in, access token expires …
```

## Ключи `oauth`

| Ключ | По умолчанию | Описание |
|---|---|---|
| `grant` | `authorization_code` | `authorization_code` — личный аккаунт: логин и refresh. `client_credentials` — сервисный аккаунт: без логина и без refresh-токена. |
| `server` | — | Имя `http`-сервера из `servers`. По его URL шлюз находит сервер авторизации и `resource`. |
| `issuer` | — | Сервер авторизации задан напрямую. Метаданные защищённого ресурса тогда не запрашиваются. |
| `authorization_url`, `token_url`, `device_authorization_url`, `registration_url` | из discovery | Явные эндпоинты. Перекрывают найденные. Если задан `token_url`, discovery не выполняется вообще. |
| `client_id` | — | Без него шлюз регистрируется сам (RFC 7591), если сервер это умеет. |
| `client_secret` | — | Для confidential client. Литерал тоже работает, но лучше шаблон: `${secret:watchword_client_secret}`. |
| `token_auth_method` | `client_secret_basic` | Или `client_secret_post`. Используется, когда есть `client_secret`. |
| `scopes` | — | Список scope. `offline_access` нужен большинству IdP, чтобы выдать refresh-токен. |
| `audience` | — | Параметр `audience` в запросе авторизации (Auth0). |
| `resource` | из discovery | RFC 8707. Передаётся при авторизации, обмене кода и refresh. |
| `redirect_uri` | `http://127.0.0.1:<порт listen>/oauth/callback` | Должен быть зарегистрирован в IdP. |
| `token_store` | `<user config dir>/watchword-gateway/tokens/<имя секрета>.json` | Файл с токенами. `~/` в начале разворачивается. |
| `refresh_skew` | `60s` | За сколько до истечения обновлять access token. |

Хранилище по умолчанию (`<user config dir>`):

- macOS — `~/Library/Application Support/watchword-gateway/tokens/`;
- Linux — `$XDG_CONFIG_HOME` или `~/.config/watchword-gateway/tokens/`.

## Discovery

1. **`server`.** Шлюз запрашивает RFC 9728 metadata по URL сервера: сначала
   `https://host/.well-known/oauth-protected-resource/<путь>`, затем
   `https://host/.well-known/oauth-protected-resource`. Оттуда берутся первый
   `authorization_servers` и `resource`. На стороне Watchword нужен
   `auth.resource_metadata` (см. README Watchword).
2. **Метаданные сервера авторизации.** Шлюз пробует по очереди:
   - `/.well-known/oauth-authorization-server<путь issuer>` (RFC 8414);
   - `/.well-known/openid-configuration<путь issuer>`;
   - `<issuer>/.well-known/openid-configuration`.
3. **Явные `*_url`** перекрывают найденные значения.

**Если IdP не принимает параметр `resource`.** Например, Microsoft Entra ID (v2)
отвечает ошибкой AADSTS901002. Тогда вместо `server` задайте `issuer`: discovery
через метаданные ресурса не выполняется, и `resource` не отправляется, пока вы
не зададите его сами.

## Регистрация клиента

- **Задан `client_id`** — используется он. Для confidential client добавьте
  `client_secret` шаблоном.
- **`client_id` не задан** — шлюз регистрируется на `registration_endpoint` как
  public client (`token_endpoint_auth_method: none`, PKCE) со своим
  `redirect_uri`. Полученный `client_id` сохраняется в `token_store` и
  используется дальше. Так работает, например, Cloudflare Workers OAuth Provider
  из README Watchword.
- Device flow всегда требует явный `client_id`.

## Логин

Флаги пишутся до имени секрета: `login --device watchword`.

| Способ | Команда | Когда |
|---|---|---|
| Браузер | `watchword-gateway login watchword` | Шлюз печатает ссылку, временно слушает `redirect_uri` и ждёт redirect. |
| Через запущенный шлюз | открыть `http://127.0.0.1:3001/oauth/login/watchword` | `serve` уже работает на этом порту (тогда команда выше не сможет занять порт и подскажет этот вариант). Удобно для Docker. |
| Device flow | `watchword-gateway login --device watchword` | Нет браузера рядом: devcontainer, удалённый хост. Шлюз печатает адрес и код. |
| Из Claude Code | `/mcp` → Authenticate, `claude mcp login <сервер>` или ссылка из ошибки / elicitation | Шлюз сам сообщает клиенту, что нужен логин. Настраивается `client_auth` и `login_prompt`, см. [client-login.md](client-login.md). |

После логина:

- шлюз пишет в лог `login complete`;
- если сервер не выдал refresh-токен, шлюз предупреждает об этом. Без
  refresh-токена логиниться придётся заново, когда истечёт access token. Добавьте
  `offline_access` или включите refresh-токены у клиента.

Повторный логин безопасен: он перезаписывает токены в `token_store`.

## Refresh

Access token обновляется:

- **заранее** — когда до истечения осталось меньше `refresh_skew`. Срок берётся
  из `expires_in` или из поля `exp`, если токен — JWT;
- **после 401 от upstream** — шлюз помечает токен устаревшим, обновляет его и
  повторяет запрос один раз.

Ротация refresh-токенов поддерживается. Если сервер вернул новый refresh-токен,
он сохраняется атомарно: временный файл → rename, права 0600, папка 0700. Если не
вернул, остаётся прежний.

### Несколько процессов

Несколько шлюзов могут делить один `token_store`: несколько stdio-процессов
(по одному на сессию Claude Code) или `serve` вместе с `login`.

- Refresh выполняется под блокировкой файла `<token_store>.lock`.
- Перед refresh шлюз перечитывает хранилище. Если другой процесс уже обновил
  токен и тот ещё свежий, берётся он, а старый refresh-токен повторно не тратится.

Это важно для серверов с обнаружением повторного использования refresh-токена: на
такое повторное использование они отзывают всю цепочку.

### Когда refresh невозможен

Если refresh-токена нет или сервер отклонил его (`invalid_grant`: токен отозван,
истёк срок сессии), шлюз не отправляет запрос в upstream, а сообщает клиенту,
что нужен логин. Как именно — задаёт `login_prompt` сервера
([client-login.md](client-login.md#login_prompt)): 401-challenge для
`client_auth: oauth`, URL elicitation или ошибка со ссылкой:

```
The MCP server "watchword" needs you to log in (OAuth secret "watchword": refresh token rejected (…)). To log in, open http://127.0.0.1:3001/oauth/login/watchword in a browser (or run `watchword-gateway login watchword`), then retry.
```

`watchword-gateway check` печатает исходную ошибку секрета:
`` oauth secret "watchword": …: login required (run `watchword-gateway login watchword`) ``.

После логина перезапускать шлюз не нужно: следующий запрос возьмёт новые токены
из `token_store`.

## client_credentials

```yaml
secrets:
  watchword:
    oauth:
      grant: client_credentials
      issuer: "https://auth.example.com/"
      client_id: "watchword-ci"
      client_secret: "${secret:watchword_client_secret}"
      audience: "https://watchword.example.com/api"
  watchword_client_secret:
    file: /run/secrets/watchword_client_secret
```

Логин не нужен, `token_store` не используется. Токен запрашивается заново, когда
истекает или когда upstream ответил 401. В Watchword identity такого токена
(`created_by`) — сервисный аккаунт, а не человек.

## Хранилище токенов

- Внутри: `client_id`/`client_secret` от динамической регистрации, access
  token, refresh-токен, срок действия.
- Права: файл 0600, папка 0700. Никому не отдавайте этот файл: refresh-токен
  даёт доступ от вашего имени.
- Выход: удалите файл и, если IdP позволяет, отзовите сессию или грант на его стороне.
- Перенос на другую машину: копирование работает, но два шлюза на разных машинах
  с одним refresh-токеном при ротации сломают друг другу цепочку. Лучше
  залогиниться на каждой машине отдельно.
- Как закрыть файл от модели в Claude Code — в [claude-code.md](claude-code.md#закрыть-модели-доступ-к-шлюзу).

## Провайдеры

Требования к токенам со стороны Watchword (`issuer`, `audience`, scope) описаны в
README Watchword, раздел «MCP OAuth with Claude.ai». Ниже — что настроить для шлюза.

### Auth0

```yaml
oauth:
  issuer: "https://TENANT.auth0.com/"
  client_id: "..."                                # Native application
  audience: "https://watchword.example.com/api"   # API Identifier
  scopes: ["offline_access", "watchword:read", "watchword:write"]
```

- `audience` обязателен: без него Auth0 выдаёт непрозрачный токен, и Watchword его
  не примет.
- Refresh-токены: scope `offline_access` плюс включённый Allow Offline Access у API.
- Allowed Callback URLs приложения: `http://127.0.0.1:3001/oauth/callback`.
- Device flow: включите grant Device Code у приложения.

### Keycloak

```yaml
oauth:
  issuer: "https://KEYCLOAK/realms/REALM"
  client_id: "watchword-gateway"                  # public client, Standard flow
  scopes: ["openid", "offline_access", "watchword:read", "watchword:write"]
```

- Valid redirect URIs клиента: `http://127.0.0.1:3001/oauth/callback`.
- `aud` в токене задаёт Audience mapper на стороне Keycloak; `audience` в шлюзе
  не нужен.
- `offline_access` даёт offline-токен, который переживает SSO-сессию. Без него
  refresh перестанет работать, когда истечёт SSO Session Max, и придётся
  логиниться заново.
- Device flow: включите OAuth 2.0 Device Authorization Grant у клиента.

### Cloudflare Workers OAuth Provider

Обычно поддерживает динамическую регистрацию, поэтому хватает `server: watchword`
без `client_id`.
