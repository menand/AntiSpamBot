CREATE TABLE IF NOT EXISTS handled_telegram_updates (
    bot_id    INTEGER NOT NULL,
    update_id INTEGER NOT NULL,
    departed_chat_id INTEGER NOT NULL DEFAULT 0,
    pending_rejoin BLOB,
    PRIMARY KEY (bot_id, update_id)
);

CREATE TABLE IF NOT EXISTS pending_captchas (
    chat_id     INTEGER NOT NULL,
    user_id     INTEGER NOT NULL,
    message_id  INTEGER NOT NULL,
    correct_idx INTEGER NOT NULL,
    expires_at  INTEGER NOT NULL,
    thread_id   INTEGER NOT NULL DEFAULT 0, -- топик форума, в котором вошёл юзер; 0 = без топика
    ephemeral_msg_id INTEGER NOT NULL DEFAULT 0, -- ≠0: капча эфемерная, удалять по этому id
    -- Стадия серии капчи (1..3): какое сообщение серии сейчас живо. Рестарт
    -- продолжает серию с этой стадии, а не с начала.
    stage       INTEGER NOT NULL DEFAULT 1,
    generation  TEXT NOT NULL DEFAULT '',
    restrict_until INTEGER NOT NULL DEFAULT 0,
    suspended   INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (chat_id, user_id)
);

CREATE TABLE IF NOT EXISTS attempts (
    chat_id    INTEGER NOT NULL,
    user_id    INTEGER NOT NULL,
    count      INTEGER NOT NULL,
    public_captcha_until INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (chat_id, user_id)
);

CREATE TABLE IF NOT EXISTS events (
    id      INTEGER PRIMARY KEY AUTOINCREMENT,
    chat_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL,
    kind    TEXT    NOT NULL, -- 'join' | 'pass' | 'kick' | 'ban' | 'spamban' | 'left' | 'abort' | 'mute' | 'suspect'
    at      INTEGER NOT NULL,
    -- Причина кика/бана: 'captcha' | 'noreply' | 'mod:<adminID>' |
    -- 'vote:<id,id,...>' | 'global'. NULL/'' — нет (join/pass и старые строки).
    reason  TEXT
);
CREATE INDEX IF NOT EXISTS idx_events_chat_at ON events(chat_id, at);
CREATE INDEX IF NOT EXISTS idx_events_chat_kind_at ON events(chat_id, kind, at);
-- Под коррелированные подзапросы PassedUsers/TopFailers/EventUsers
-- (поиск последнего join/pass конкретного юзера без скана всех событий чата).
CREATE INDEX IF NOT EXISTS idx_events_chat_user_kind_at ON events(chat_id, user_id, kind, at);
-- Под прунинг: PruneEvents фильтрует и сортирует по at; без ведущего at
-- каждый батч — скан всей таблицы (TEMP B-TREE) на единственном соединении.
CREATE INDEX IF NOT EXISTS idx_events_at ON events(at);

-- New funnel entries are keyed by their join event. The terminal event
-- and its effect on the entry are written in the same SQLite transaction.
CREATE TABLE IF NOT EXISTS funnel_entries (
    join_event_id INTEGER PRIMARY KEY REFERENCES events(id) ON DELETE CASCADE,
    closed_at     INTEGER,
    outcome       TEXT
);
CREATE TRIGGER IF NOT EXISTS open_funnel_entry AFTER INSERT ON events
WHEN NEW.kind = 'join'
BEGIN
    UPDATE funnel_entries SET closed_at = NEW.at, outcome = 'rejoined'
    WHERE closed_at IS NULL AND join_event_id IN (
        SELECT id FROM events
        WHERE chat_id = NEW.chat_id AND user_id = NEW.user_id AND kind = 'join' AND at <= NEW.at
    );
    INSERT INTO funnel_entries (join_event_id) VALUES (NEW.id);
END;
CREATE TRIGGER IF NOT EXISTS close_funnel_entry AFTER INSERT ON events
WHEN NEW.kind IN ('pass', 'kick', 'ban', 'spamban', 'left', 'abort', 'funnel_close')
BEGIN
    UPDATE funnel_entries SET closed_at = NEW.at, outcome = NEW.kind
    WHERE closed_at IS NULL AND join_event_id = (
        SELECT j.id FROM events j
        WHERE j.chat_id = NEW.chat_id AND j.user_id = NEW.user_id
          AND j.kind = 'join' AND j.at <= NEW.at
        ORDER BY j.at DESC, j.id DESC LIMIT 1
    );
END;

CREATE TABLE IF NOT EXISTS members (
    chat_id   INTEGER NOT NULL,
    user_id   INTEGER NOT NULL,
    joined_at INTEGER NOT NULL,
    PRIMARY KEY (chat_id, user_id)
);

-- Последнее замеченное добавление стороннего бота. Боты не проходят капчу
-- и не должны попадать в статистику входов. added_by=0, если автор скрыт.
CREATE TABLE IF NOT EXISTS bot_additions (
    chat_id  INTEGER NOT NULL,
    bot_id   INTEGER NOT NULL,
    added_at INTEGER NOT NULL,
    added_by INTEGER NOT NULL,
    PRIMARY KEY (chat_id, bot_id)
);

CREATE TABLE IF NOT EXISTS message_counts (
    chat_id        INTEGER NOT NULL,
    day            TEXT    NOT NULL, -- 'YYYY-MM-DD', день по МСК (storage.DayOf)
    newcomer_count INTEGER NOT NULL DEFAULT 0,
    oldtimer_count INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (chat_id, day)
);

-- Один факт на сообщение независимо от повторных запросов и правок.
-- После переноса в супергруппу старые ID теряют смысл и становятся NULL.
CREATE TABLE IF NOT EXISTS ai_message_checks (
    chat_id    INTEGER NOT NULL,
    day        TEXT NOT NULL,
    message_id INTEGER,
    UNIQUE (chat_id, day, message_id)
);

-- Активность по (chat, user): накопительные счётчики + время первого/последнего
-- сообщения. Нужна для детекта тишины и накопительных топов.
CREATE TABLE IF NOT EXISTS user_activity (
    chat_id          INTEGER NOT NULL,
    user_id          INTEGER NOT NULL,
    first_message_at INTEGER,
    last_message_at  INTEGER,
    message_count    INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (chat_id, user_id)
);

-- Дневные счётчики сообщений по юзерам — для запросов топа писателей за окно времени.
CREATE TABLE IF NOT EXISTS user_message_counts (
    chat_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL,
    day     TEXT    NOT NULL,
    count   INTEGER NOT NULL,
    PRIMARY KEY (chat_id, user_id, day)
);
CREATE INDEX IF NOT EXISTS idx_umc_chat_day ON user_message_counts(chat_id, day);
CREATE INDEX IF NOT EXISTS idx_umc_chat_user ON user_message_counts(chat_id, user_id);
-- Кросс-чатовое доверие антиспама: выборка по одному юзеру без chat_id.
CREATE INDEX IF NOT EXISTS idx_umc_user ON user_message_counts(user_id, chat_id);

-- Кэш отображаемых имён, чтобы рендерить упоминания без похода в Telegram на каждый /stats.
CREATE TABLE IF NOT EXISTS user_info (
    user_id    INTEGER PRIMARY KEY,
    first_name TEXT,
    last_name  TEXT,
    username   TEXT,
    updated_at INTEGER NOT NULL
);
-- Резолв @username в модкомандах без полного скана вечной таблицы.
CREATE INDEX IF NOT EXISTS idx_user_info_username ON user_info(username COLLATE NOCASE);

-- Известные чаты: пополняются попутно из каждого видимого нами chat_member-
-- и message-апдейта. Используются меню /chats для списка чатов (владелец бота
-- видит все, админ чата — свои).
CREATE TABLE IF NOT EXISTS chats (
    chat_id         INTEGER PRIMARY KEY,
    title           TEXT,
    type            TEXT,
    username        TEXT,
    -- Когда бота впервые увидели в чате (my_chat_member «бот присутствует»).
    -- NULL = чат жил до введения колонки; /info тогда показывает фолбэк по
    -- самому раннему событию. Пишется один раз, переносится при апгрейде
    -- basic group → supergroup (MigrateChat строку реестра удаляет).
    bot_added_at    INTEGER,
    updated_at      INTEGER NOT NULL,
    -- Статус подтверждения чата владельцем бота: 'approved' | 'pending' |
    -- 'rejected'. 'approved' (в т.ч. строки, созданные до фичи) — бот
    -- работает; 'pending' — ждёт решения владельца, чат инертен;
    -- 'rejected' — владелец отклонил, бот не активен (обычно выходит).
    approval_status TEXT NOT NULL DEFAULT 'approved'
);

-- Настраиваемое пер-чатовое поведение. Нет строки = дефолты (приветствие
-- включено, attempts/интервал серий берутся из глобального конфига, ежедневные
-- дайджесты выключены).
--
-- Nullable-колонки (max_attempts, captcha_interval_minutes) означают
-- «использовать глобальный env-дефолт»; non-null значение его переопределяет.
CREATE TABLE IF NOT EXISTS chat_settings (
    chat_id                 INTEGER PRIMARY KEY,
    greeting_enabled        INTEGER NOT NULL DEFAULT 1,
    max_attempts            INTEGER,
    captcha_timeout_seconds INTEGER, -- легаси (секунды одиночного таймаута); заменён на captcha_interval_minutes
    captcha_interval_minutes INTEGER, -- NULL = дефолт; интервал между сообщениями серии капчи/напоминаний
    daily_stats_enabled     INTEGER NOT NULL DEFAULT 0,
    daily_stats_utc_hour    INTEGER,
    last_daily_stats_day    TEXT,
    captcha_mode            TEXT,
    greeting_text           TEXT, -- NULL = встроенное приветствие по умолчанию
    -- JSON-массив telego.MessageEntity кастомного приветствия (жирный/курсив,
    -- офсеты в UTF-16); NULL = шаблон плоский, рендер экранирует как раньше.
    greeting_entities       TEXT,
    -- Режим «после капчи»: none | greet | reply. NULL = деривация из
    -- легаси-флагов (reply_check_enabled → reply, greeting_enabled → greet,
    -- иначе none). Легаси-флаги перестали быть UI-тумблерами, но остаются
    -- источником деривации и полем одноразовой миграции текстов.
    welcome_mode            TEXT,
    reply_text              TEXT, -- NULL = встроенный текст проверки (режим reply)
    -- JSON-массив telego.MessageEntity кастомного текста ПРОВЕРКИ (режим
    -- reply); офсеты в UTF-16; NULL = шаблон плоский. greeting_entities —
    -- для режима greet.
    reply_entities          TEXT,
    silent_announce_enabled INTEGER NOT NULL DEFAULT 1,
    fuzzy_spam_enabled      INTEGER NOT NULL DEFAULT 1,
    spam_check_enabled      INTEGER NOT NULL DEFAULT 0,
    spam_threshold          INTEGER, -- легаси (вердикт теперь бинарный); колонка живёт ради миграций
    spam_whitelist_msgs     INTEGER, -- NULL = 5; сообщений до белого списка
    spam_vote_margin        INTEGER, -- NULL = 3; перевес голосов для вердикта
    reply_check_enabled     INTEGER NOT NULL DEFAULT 0, -- легаси: деривация welcome_mode, когда он NULL; UI не переключает
    reply_check_seconds     INTEGER, -- легаси (серия напоминаний живёт на captcha_interval_minutes); не читается
    ephemeral_enabled       INTEGER NOT NULL DEFAULT 0, -- служебные сообщения эфемерно (Bot API 10.2)
    quarantine_enabled      INTEGER NOT NULL DEFAULT 0, -- карантин новичков: только текст без ссылок/пересылок
    quarantine_hours        INTEGER  -- NULL = 1 час; длительность карантина
);

-- Приветствия бота по (chat, user): помним message_id, чтобы при спам-бане
-- снести и «Добро пожаловать, X!» — revoke стирает только сообщения юзера.
-- Повторный вход перезаписывает строку; старше 48 ч чистятся свипером
-- (Telegram всё равно не даёт боту удалять сообщения старше 48 ч).
CREATE TABLE IF NOT EXISTS greetings (
    chat_id    INTEGER NOT NULL,
    user_id    INTEGER NOT NULL,
    message_id INTEGER NOT NULL,
    sent_at    INTEGER NOT NULL,
    PRIMARY KEY (chat_id, user_id)
);

-- У старых образцов текст и время подтверждения могут быть неизвестны.
CREATE TABLE IF NOT EXISTS confirmed_spam (
    fingerprint TEXT PRIMARY KEY NOT NULL,
    message_json TEXT,
    approved_at INTEGER
) WITHOUT ROWID;

-- Отдельно от действующих образцов и от очереди исполнения банов.
CREATE TABLE IF NOT EXISTS pending_spam_samples (
    id          INTEGER PRIMARY KEY, -- ID решения о бане, не переиспользуется
    fingerprint TEXT NOT NULL UNIQUE,
    chat_id     INTEGER NOT NULL,
    author_id   INTEGER NOT NULL,
    preview     TEXT NOT NULL,
    created_at  INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS spam_sample_cards (
    sample_id  INTEGER NOT NULL REFERENCES pending_spam_samples(id) ON DELETE CASCADE,
    bot_id     INTEGER NOT NULL,
    owner_id   INTEGER NOT NULL,
    message_id INTEGER NOT NULL, -- 0 при неудачной доставке
    retry_at   INTEGER NOT NULL,
    PRIMARY KEY (sample_id, bot_id, owner_id)
);

-- Активные голосования «спам/не спам»: плашка бота под подозрительным
-- сообщением. Всё состояние в БД — переживает рестарты без таймеров.
CREATE TABLE IF NOT EXISTS spam_votes (
    sample_unverified INTEGER NOT NULL DEFAULT 1,
    chat_id       INTEGER NOT NULL,
    bot_msg_id    INTEGER NOT NULL, -- сообщение-плашка с кнопками
    fingerprint   TEXT NOT NULL DEFAULT '',
    sample_preview TEXT NOT NULL DEFAULT '',
    extra_ids     TEXT NOT NULL DEFAULT '[]',
    target_msg_id INTEGER NOT NULL, -- подозрительное сообщение
    author_id     INTEGER NOT NULL,
    -- Кто запустил голосование командой /spam; 0 = плашка ИИ (спам-чек или
    -- профиль). Инициатор исключён из голосования в своём репорте.
    initiator_id  INTEGER NOT NULL DEFAULT 0,
    prob          INTEGER NOT NULL, -- legacy NOT NULL: всегда 100, никогда не показывается
    created_at    INTEGER NOT NULL,
    PRIMARY KEY (chat_id, bot_msg_id)
);

CREATE TABLE IF NOT EXISTS spam_ballots (
    chat_id    INTEGER NOT NULL,
    bot_msg_id INTEGER NOT NULL,
    voter_id   INTEGER NOT NULL,
    is_spam    INTEGER NOT NULL,
    PRIMARY KEY (chat_id, bot_msg_id, voter_id)
);

-- Пробы «одна плашка на автора» (PutSpamVoteOnce/HasPendingVoteForAuthor/
-- TakeSpamVoteByAuthor) ищут по автору: HasPendingVoteForAuthor стоит на
-- горячем пути спам-чека перед каждым LLM-вызовом.
CREATE INDEX IF NOT EXISTS idx_spam_votes_chat_author ON spam_votes(chat_id, author_id);

-- Принятые вердикты, ожидающие исполнения или завершения подтверждённого результата.
CREATE TABLE IF NOT EXISTS spam_verdicts (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    chat_id       INTEGER NOT NULL,
    bot_msg_id    INTEGER NOT NULL,
    fingerprint   TEXT NOT NULL DEFAULT '',
    sample_preview TEXT NOT NULL DEFAULT '',
    extra_ids     TEXT NOT NULL DEFAULT '[]',
    target_msg_id INTEGER NOT NULL,
    author_id     INTEGER NOT NULL,
    initiator_id  INTEGER NOT NULL,
    prob          INTEGER NOT NULL,
    created_at    INTEGER NOT NULL,
    is_spam       INTEGER NOT NULL,
    owner_confirmed INTEGER NOT NULL DEFAULT 0,
    why           TEXT NOT NULL,
    ballots       TEXT NOT NULL,
    outcome       TEXT NOT NULL DEFAULT '',
    fanout_ready  INTEGER NOT NULL DEFAULT 0,
    ban_reason    TEXT NOT NULL DEFAULT '',
    retry_not_before INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_spam_verdicts_chat_author ON spam_verdicts(chat_id, author_id);

CREATE TABLE IF NOT EXISTS spam_verdict_targets (
    verdict_id INTEGER NOT NULL REFERENCES spam_verdicts(id) ON DELETE CASCADE,
    chat_id    INTEGER NOT NULL,
    status     INTEGER NOT NULL DEFAULT 0,
    retry_not_before INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (verdict_id, chat_id)
);

CREATE TABLE IF NOT EXISTS chat_spam_decisions (
    chat_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL,
    verdict_id INTEGER NOT NULL DEFAULT 0,
    pardon_id INTEGER NOT NULL DEFAULT 0,
    pardon_at INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (chat_id, user_id)
);

-- Общая база спамеров: вердикт «спам» в любом чате баним во всех чатах бота,
-- а при входе такого юзера в новый чат — мгновенный бан вместо капчи.
-- Ручной разбан админом в любом чате снимает флаг (DeleteSpamBanned из
-- handleChatMember) — иначе ошибочный вердикт был бы неисправим.
CREATE TABLE IF NOT EXISTS spam_banned (
    user_id INTEGER PRIMARY KEY,
    chat_id INTEGER NOT NULL, -- чат, где вынесен вердикт
    at      INTEGER NOT NULL,
    decision_id INTEGER NOT NULL DEFAULT 0
);

-- Ожидания «ответь на приветствие» (режим reply_check): после капчи юзер
-- обязан написать что-нибудь до expires_at, иначе кик. Переживают рестарт
-- по образцу pending_captchas. Приветствие-якорь сносится при кике за
-- молчание по id из таблицы greetings (TakeGreetingMsg).
CREATE TABLE IF NOT EXISTS pending_replies (
    spam_verdict_id INTEGER REFERENCES spam_verdicts(id) ON DELETE SET NULL,
    chat_id         INTEGER NOT NULL,
    user_id         INTEGER NOT NULL,
    expires_at      INTEGER NOT NULL,
    -- Стадия серии напоминаний (1..3): какое приветствие-якорь сейчас живо.
    stage           INTEGER NOT NULL DEFAULT 1,
    -- Топик форума для повторных отправок якоря; 0 = без топика.
    thread_id       INTEGER NOT NULL DEFAULT 0,
    greeting_msg_id INTEGER NOT NULL DEFAULT 0,
    welcome_claimed INTEGER NOT NULL DEFAULT 0,
    suspended       INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (chat_id, user_id)
);

-- Отслеживание осмысленного ответа на «приветствие с ответом»: бот копирует
-- сообщение в служебный чат через 1/5/15/60 минут и сразу удаляет копию.
-- «message to copy not found» = сообщение удалено, успех = живо. Текст —
-- снимок на момент ответа/последней правки (для отчёта «было → стало»).
-- stage — индекс следующей пробы в replyWatchOffsets (0..3), next_at — её
-- unix-время. deleted_by: '' = не бот/неизвестно, 'bot:del'|'bot:kick'|
-- 'bot:ban'|'bot:spam'|'bot:quarantine'|'bot:captcha' = удалил сам бот;
-- сохраняется первая непустая метка (первый бот-удалитель побеждает).
-- edit_reports/edit_notified_at — поток правок в ЛС владельца ограничен:
-- первая карточка сразу, дальше не чаще раза в 5 минут и максимум 3 карточки
-- на наблюдение (снимок текста при этом обновляется всегда).
-- report_attempts — сколько раз не удалось доставить карточку об удалении
-- (строка возвращается с next_at=+5m, максимум 3 попытки).
CREATE TABLE IF NOT EXISTS reply_watches (
    chat_id          INTEGER NOT NULL,
    user_id          INTEGER NOT NULL,
    message_id       INTEGER NOT NULL,
    text             TEXT    NOT NULL,
    answered_at      INTEGER NOT NULL,
    stage            INTEGER NOT NULL DEFAULT 0,
    next_at          INTEGER NOT NULL,
    deleted_by       TEXT    NOT NULL DEFAULT '',
    edit_reports     INTEGER NOT NULL DEFAULT 0,
    edit_notified_at INTEGER NOT NULL DEFAULT 0,
    report_attempts  INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (chat_id, message_id)
);
-- Фоновая проба ищет созревшие строки по next_at; свипер — по answered_at.
-- (chat_id, user_id) — метки «удалил бот» при /kick|/ban|спам-бане (revoke
-- стирает все сообщения юзера одним вызовом).
CREATE INDEX IF NOT EXISTS idx_reply_watches_next ON reply_watches(next_at);
CREATE INDEX IF NOT EXISTS idx_reply_watches_answered ON reply_watches(answered_at);
CREATE INDEX IF NOT EXISTS idx_reply_watches_chat_user ON reply_watches(chat_id, user_id);

-- Доверенные (chat, user): добавлены админом командой /whitelist — входят в
-- чат без капчи, reply-ожидания и профиль-чека; доверие в чате перекрывает и
-- глобальную базу спамеров при входе в ЭТОТ чат. Снимается только вручную
-- (удалением строки из БД).
CREATE TABLE IF NOT EXISTS trusted_users (
    chat_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL,
    at      INTEGER NOT NULL,
    PRIMARY KEY (chat_id, user_id)
);

-- Активный карантин новичков по (chat, user): рестрикт «только текст» уже
-- применён серверно (until_date), эта таблица держит рестарт-безопасность
-- бот-сайд цензора (удаление ссылок и текстовых форвардов), флаг разового
-- эфемерного пояснения и список для отпуска при выключении карантина.
CREATE TABLE IF NOT EXISTS chat_quarantine (
    chat_id  INTEGER NOT NULL,
    user_id  INTEGER NOT NULL,
    until_at INTEGER NOT NULL, -- Telegram снимет рестрикт сам, серверно
    warned   INTEGER NOT NULL DEFAULT 0, -- эфемерное пояснение уже показано
    PRIMARY KEY (chat_id, user_id)
);

-- Полный текстовый след сообщений обслуживаемых чатов — для расширенного
-- сбора статистики (инструмент msgtool). Пишется только при включённом
-- MESSAGE_CAPTURE_ENABLED; иначе таблица остаётся пустой.
--
-- Текст живёт здесь «горячим» дольше MESSAGE_ARCHIVE_HOT_DAYS (дефолт 7),
-- дальше фоновая архивация (internal/bot/archive.go) складывает день в
-- дневной zstd-JSONL рядом с БД и удаляет hot-строки этого дня по прочитанной
-- границе id (строки, вставленные после чтения дня, переживают прогон и
-- дописываются следующим тиком слиянием). День — единица партиционирования,
-- операция идемпотентна. Каждая строка самодостаточна (цитата денормализована)
-- — архив читается без joins.
--
-- kind: 'text' (текст) | 'caption' (подпись к медиа) | 'media' (вложение без
-- подписи: стикер, фото, опрос — text пустой, has_media=1) | 'edit'
-- (отредактированная версия; оригинальное сообщение остаётся отдельной строкой
-- — обе версии связаны общим tg_msg_id, ts правки = message.EditDate, чтобы
-- поздняя правка не легла в давно заархивированный день).
CREATE TABLE IF NOT EXISTS messages (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    chat_id      INTEGER NOT NULL,
    user_id      INTEGER NOT NULL,
    tg_msg_id    INTEGER NOT NULL,           -- id сообщения Telegram (связь оригинал↔правка)
    ts           INTEGER NOT NULL,           -- unix: для kind='edit' это EditDate (время правки!), иначе Date
    day          TEXT    NOT NULL,           -- 'YYYY-MM-DD' по МСК (storage.DayOf)
    kind         TEXT    NOT NULL,           -- 'text' | 'caption' | 'media' | 'edit'
    text         TEXT,                       -- текст или подпись; NULL = медиа без подписи
    has_media    INTEGER NOT NULL DEFAULT 0, -- был ли вложение (само вложение не храним)
    reply_msg_id INTEGER,                    -- id сообщения-цитаты; NULL = не ответ
    reply_uid    INTEGER,                    -- автор цитаты (user_id)
    reply_author TEXT,                       -- отображаемое имя автора цитаты (для ЛЛМ без joins)
    reply_text   TEXT,                       -- обрезанный текст цитаты
    created_at   INTEGER NOT NULL
);
-- Архиватор находит незакрытые дни без полного скана.
CREATE INDEX IF NOT EXISTS idx_messages_day ON messages(day);
CREATE INDEX IF NOT EXISTS idx_messages_ts ON messages(ts);
CREATE INDEX IF NOT EXISTS idx_messages_chat_ts ON messages(chat_id, ts);
CREATE INDEX IF NOT EXISTS idx_messages_user_ts ON messages(user_id, ts);

-- Message IDs and quoted message IDs remain scoped to their original chat.
CREATE TABLE IF NOT EXISTS message_chat_moves (
    old_id INTEGER PRIMARY KEY,
    new_id INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_message_chat_moves_new ON message_chat_moves(new_id);

-- Служебные метки бота (ключ-значение): например, announced_version —
-- последняя версия, о которой разосланы ЛС-оповещения.
CREATE TABLE IF NOT EXISTS bot_meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

-- Образцы только добавляются. Обе ветки подтверждения меняют версию в той же транзакции.
CREATE TRIGGER IF NOT EXISTS confirmed_spam_insert AFTER INSERT ON confirmed_spam
BEGIN
    INSERT INTO bot_meta(key, value) VALUES ('fuzzy_spam_version', 1)
    ON CONFLICT(key) DO UPDATE SET value = CAST(value AS INTEGER) + 1;
END;

-- Глобальные (не пер-чатовые) настройки ЛС-уведомлений. Имя историческое:
-- spam_notify/mod_notify доступны только владельцам (OWNER_IDS), а
-- daily_report — и админам чатов, так что owner_id хранит любой user id.
CREATE TABLE IF NOT EXISTS owner_settings (
    owner_id        INTEGER PRIMARY KEY,
    spam_notify     INTEGER NOT NULL DEFAULT 0, -- слать в ЛС подозрения и вердикты
    mod_notify      INTEGER NOT NULL DEFAULT 0, -- слать в ЛС кики/баны (капча со 2-й попытки, молчание, /kick, /ban)
    daily_report    INTEGER NOT NULL DEFAULT 0, -- слать в ЛС утреннюю сводку за вчера по чатам юзера
    last_report_day TEXT,                       -- маркер отправки сводки (день МСК), NULL = ещё не слали
    captcha_notify  INTEGER NOT NULL DEFAULT 0, -- слать в ЛС ВСЕ провалы капчи (mod_notify шлёт только повторные)
    version_notify  INTEGER NOT NULL DEFAULT 1, -- слать ЛС «бот обновлён»; единственный opt-out тумблер (нет строки = ВКЛ)
    last_stats_period TEXT                      -- последний выбранный период статистики DM-меню, NULL = неделя
);

-- Последнее сообщение с личным дайджестом. При повторе дополняем тот же
-- экран, храня хеш его содержимого. Следующие сутки заменяют строку.
CREATE TABLE IF NOT EXISTS daily_report_progress (
    user_id    INTEGER PRIMARY KEY,
    day        TEXT NOT NULL,
    message_id INTEGER NOT NULL,
    body_hash  TEXT NOT NULL
);

-- Последнее отправленное юзеру ЛС-сообщение-экран каждого вида: показ нового
-- экрана того же вида удаляет прошлый (SwapDMScreen возвращает прежний id).
-- Так в личке не копятся стопки старых меню/списков/файлов логов. Виды:
-- 'panel' — экраны меню (/start, /chats, /help, /info, /whatsnew);
-- 'logs' — сообщения команды /logs (файл лога и отбивки);
-- 'prompt' — флоу ввода текста «после капчи» (промпт и его переспросы);
-- 'notice' — служебные отбивки (отказ в доступе, пояснения про ключи).
CREATE TABLE IF NOT EXISTS dm_screens (
    user_id    INTEGER NOT NULL,
    kind       TEXT    NOT NULL,
    message_id INTEGER NOT NULL,
    at         INTEGER NOT NULL,
    PRIMARY KEY (user_id, kind)
);

-- Связка «служебное сообщение бота в ЛС» → «сообщение в чате»: владелец
-- отвечает реплаем в личке, бот публикует его текст в исходном чате от своего
-- имени. Bot API не отдаёт id исходного сообщения для форвардов юзеров
-- (MessageOriginUser без message_id), поэтому карту строим сами в момент
-- форварда/отправки карточки. is_forward = 1 — это сам форвард (на него можно
-- ответить частичной цитатой), 0 — соседняя карточка (цитата была бы
-- фрагментом карточки, а не исходного сообщения). bot_id в PK: нумерация
-- сообщений в ЛС своя у каждого бота, а БД переживает смену BOT_TOKEN — без
-- привязки карточка старого бота увела бы ответ в чужой чат.
CREATE TABLE IF NOT EXISTS owner_dm_links (
    bot_id        INTEGER NOT NULL,
    owner_id      INTEGER NOT NULL,
    dm_message_id INTEGER NOT NULL,
    chat_id       INTEGER NOT NULL,
    thread_id     INTEGER NOT NULL DEFAULT 0,
    source_msg_id INTEGER NOT NULL,
    is_forward    INTEGER NOT NULL DEFAULT 0,
    at            INTEGER NOT NULL,
    PRIMARY KEY (bot_id, owner_id, dm_message_id)
);
CREATE INDEX IF NOT EXISTS idx_owner_dm_links_at ON owner_dm_links(at);

-- Остальные чаты после подтверждения полного разбана в исходном.
CREATE TABLE IF NOT EXISTS full_unban_targets (
    pardon_id INTEGER NOT NULL,
    chat_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL,
    requester_id INTEGER NOT NULL,
    retry_not_before INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (pardon_id, chat_id)
);

-- Принятые решения о допуске, для которых ещё не подтверждены права Telegram.
CREATE TABLE IF NOT EXISTS pending_admissions (
    requester_id INTEGER NOT NULL DEFAULT 0,
    retry_not_before INTEGER NOT NULL DEFAULT 0,
    chat_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL,
    generation TEXT NOT NULL,
    action TEXT NOT NULL,
    message_id INTEGER NOT NULL,
    ephemeral_msg_id INTEGER NOT NULL,
    thread_id INTEGER NOT NULL,
    release_needed INTEGER NOT NULL,
    closes_check INTEGER NOT NULL,
    quarantine_until INTEGER NOT NULL,
    unban_done INTEGER NOT NULL DEFAULT 0,
    ban_pending INTEGER NOT NULL DEFAULT 0,
    pardon_id INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (chat_id, user_id)
);

CREATE TABLE IF NOT EXISTS pending_manual_mutes (
    chat_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL,
    generation TEXT NOT NULL,
    until_date INTEGER NOT NULL,
    reason TEXT NOT NULL,
    PRIMARY KEY (chat_id, user_id)
);

CREATE TABLE IF NOT EXISTS pending_punishments (
    chat_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL,
    generation TEXT NOT NULL,
    kind TEXT NOT NULL,
    reason TEXT NOT NULL,
    detail TEXT NOT NULL,
    attempt INTEGER NOT NULL,
    ban_until INTEGER NOT NULL,
    ban_confirmed INTEGER NOT NULL DEFAULT 0,
    retry_not_before INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (chat_id, user_id)
);
