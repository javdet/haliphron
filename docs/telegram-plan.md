# Telegram-бот — план реализации

Статус: этап 1 (вариант A — супергруппа с топиками) реализован и выпущен в 0.7.5;
как его настроить — `docs/how-to/connect-a-telegram-bot.md`. Вариант B (топики в
личке с ботом), webhook-транспорт, топик на задачу и алерты — следующие этапы (§8).

## 1. Цель

Так же, как с Mattermost и Slack: сообщение, адресованное боту в Telegram,
становится run'ом, а окончание run'а — ответом в том же треде. Правила
(что считается обращением, промпт, роль, окно «тред слушает без упоминания»,
ответ, отказ) — общие, из `backend/app/chat.go`; адаптер — только транспорт.

## 2. Что в Telegram считается тредом

| Вариант | Тред | Для кого |
|---|---|---|
| **A. Супергруппа с Topics (форум)** | топик, `message_thread_id` | команда. **Этап 1** |
| **B. Личка с ботом с включёнными топиками** (Bot API 9.3+, `setMySettings` в 10.5) | топик в личке | один человек; этап 2 |
| C. Обычная группа / General-топик форума | цепочка reply | запасной вариант, работает сразу |

Ключ треда считает адаптер, одно правило для всех вариантов:

1. есть `message_thread_id` и `is_topic_message` → тред `"<chat_id>:t<thread_id>"`;
2. иначе сообщение — настоящий reply → тред родителя из журнала (или сам
   родитель, если его в журнале нет);
3. иначе сообщение само начинает тред: `"<chat_id>:<message_id>"`.

В топике форума каждое сообщение формально — reply на служебное
`forum_topic_created`; такой reply не считается ответом на сообщение.

Ответ в тред: топик → `message_thread_id`; иначе `reply_parameters` на корень
цепочки с `allow_sending_without_reply`.

## 3. Чем Telegram отличается от Mattermost и Slack

1. **Bot API не читает историю.** Нет аналога `conversations.replies`, а
   `ChatPlatform.Thread` нужен на каждое сообщение в треде. Поэтому адаптер ведёт
   **журнал** (`chat_journal`): всё, что бот увидел в разрешённых чатах, правки и
   свои ответы. `Thread` и `RecentPosts` читают журнал. Бот не знает сообщений до
   своего добавления и пропущенных дольше 24 ч (столько Telegram хранит апдейты).
   Чтобы видеть все сообщения группы, бот должен быть **администратором**
   (или с выключенным privacy mode).
2. **Один потребитель апдейтов.** `getUpdates` и webhook взаимоисключающие,
   параллельные `getUpdates` получают 409. Поэтому опрашивает **одна** реплика:
   лидер по `pg_try_advisory_lock` на выделенном соединении, остальные ждут.
   Корректность от лидера не зависит — повтор доставки отсекает claim в
   `chat_triggers`; лидер нужен, чтобы не было 409. `offset` подтверждается
   только после того, как вся пачка обработана (at-least-once).
3. **Боту может написать кто угодно.** В Mattermost/Slack круг людей ограничен
   workspace, в Telegram — нет. Поэтому **allow-list чатов обязателен**
   (`chat_integrations.allowed_chats`); без него интеграцию нельзя включить.
   Правило в `app` (`Chat.Allows`), сообщения из других чатов не журналируются
   и игнорируются; id такого чата пишется в лог (info, раз на чат) — так
   оператор узнаёт id своей группы. id лички равен id пользователя, поэтому тот
   же список подойдёт для варианта B.
4. **Идентификаторы.** `message_id` уникален внутри чата → ключ
   `"<chat_id>:<message_id>"`, как `<channel>:<ts>` у Slack; 64 символа хватает.
   При включении Topics группа превращается в супергруппу и **меняет id**
   (`migrate_to_chat_id`) — бот пишет в лог новый id, если старый был разрешён.
5. **Профиль.** Email недоступен, `username` есть не у всех (тогда actor —
   `telegram:<user_id>`), полное имя = `first_name last_name`.
6. **Упоминания.** entities `mention` (`@bot`) и `text_mention`; reply на
   сообщение бота тоже считается обращением. Упоминание другого человека —
   `MentionsOthers`. Анонимные админы и сообщения от имени канала считаются
   автоматикой и игнорируются.
7. **Ответ.** Лимит 4096 UTF-16 code units → по умолчанию `max_post_runes` 4000,
   больше 4096 сервер не принимает; адаптер дорезает по UTF-16. Markdown агента →
   Telegram HTML (`<b>`, `<code>`, `<pre>`); если Telegram отвечает «can't parse
   entities», тот же текст уходит без разметки.
8. **Реакция** 👀 через `setMessageReaction` (best effort, как везде).
9. **Файлы** через `getFile`, до 20 МБ; больше — `ChatFileError` с причиной.
   Токен бота — часть URL Bot API, поэтому URL никогда не логируется, а из ошибок
   транспорта вырезается.

## 4. Настройка на стороне Telegram (вариант A)

1. @BotFather → `/newbot` → токен.
2. Новая группа → в настройках группы включить **Topics** (группа станет
   супергруппой, id изменится).
3. Добавить бота и назначить администратором с правом **Manage topics**.
4. Написать в группе любое сообщение с упоминанием бота → в логе бэкенда
   строка с id чата → внести id в «Allowed chats» интеграции.

Подробно — `docs/how-to/connect-a-telegram-bot.md`.

## 5. Схема (миграция `0029_telegram.sql`)

- `'telegram'` в CHECK `chat_triggers.platform`, `chat_integrations.platform`,
  домене `created_via`;
- `chat_integrations.transport` += `'polling'` (единственный транспорт Telegram
  на этапе 1);
- `chat_integrations.allowed_chats text[] NOT NULL DEFAULT '{}'` — общая колонка;
  пустой список у Mattermost/Slack = любой канал, у Telegram запрещён при
  `enabled`;
- `chat_journal` — журнал сообщений: `(platform, message_id)` PK, `channel_id`,
  `thread_id`, автор, текст (≤ 64 КБ), файлы (jsonb), `from_self`/`from_bot`/
  `system`, `kind`, `created_at`, `recorded_at`. Ретеншн — 14 дней, чистит
  поллер-лидер раз в час. Таблица ровного потока, поэтому `DELETE` (а не
  партиции, как у `run_notes`): место переиспользуется, пик не растёт. Текст
  журнала не логируется ни на каком уровне.

## 6. Код

| Слой | Что |
|---|---|
| `backend/app` | `ChatPlatformTelegram`, секрет `telegram-bot-token`, валидация (transport `polling`, allow-list, ≤ 4096), `ChatConfig.AllowedChats` и `Chat.Allows`, use cases журнала и лидерства |
| `backend/store` | `chat_journal.go` (запись, тред, корень, недавние посты, очистка), `TryHoldSessionLock` |
| `backend/telegram` | `client.go` (Bot API на stdlib), `events.go` (Update → `ChatMessage`, ключ треда), `render.go` (Markdown → HTML, UTF-16), `poller.go` (лидер, long poll, журнал, диспетчер), `supervisor.go` |
| `backend/config`, `cmd` | `HALIPHRON_TELEGRAM_*`, запуск рядом со Slack |
| `backend/restapi` | `GET/PUT /integrations/telegram`, `allowed_chats` у всех |
| chart, UI | блок `telegram:` в values, карточка Telegram |

## 7. Тесты

- `backend/telegram`: разбор апдейтов (топик, reply-цепочка, служебный reply на
  `forum_topic_created`, entities в UTF-16, правки, анонимный админ), рендер.
- `test/backend/telegram_test.go`: фейковый Bot API на `httptest` — упоминание в
  топике запускает run с историей топика из журнала, ответ уходит в топик, чат
  вне allow-list ничего не запускает и не журналируется, две реплики → один
  поллер, токен не попадает в лог.
- `test/store`: домены, журнал.

## 8. Следующие этапы

1. **Вариант B** — личка с топиками: `setMySettings{has_topics_enabled,
   allows_users_to_create_topics, has_topic_sidebar}` из бэкенда при старте
   (флаг в интеграции), allow-list по id пользователя. Ключ треда уже работает.
2. **Топик на задачу**: упоминание в General → `createForumTopic` с названием из
   начала задачи и ответ уже там.
3. **Webhook-транспорт** для инсталляций с публичным HTTPS: `setWebhook` с
   `secret_token`, проверка `X-Telegram-Bot-Api-Secret-Token`, порты
   443/80/88/8443.
4. **Алерты**: `RecentPosts` уже читает журнал; нужно разрешить `telegram` в
   `alert_receivers.chat_platform` и включить Bot-to-Bot режим, чтобы бот видел
   посты Alertmanager'а.
5. Автовыход из чатов вне allow-list (`leaveChat` по `my_chat_member`) —
   отложено: при апгрейде группы до супергруппы id меняется, и бот ушёл бы из
   своей же группы.
