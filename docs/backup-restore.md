# Резервная копия и восстановление

Команды для Linux-хоста, где запущен локальный Docker daemon. Выполняй их из каталога Compose с доступом к файлам Docker volume. Установи `sqlite3` и `sha256sum` на хосте. В образе бота есть `msgtool`, а `sqlite3` отсутствует. Для проверки на хосте собери `bin/msgtool` командой `make build`.

## Создание копии

Для согласованной копии приостанови минутный cron автодеплоя, затем останови сервис через `docker compose stop bot`. Остановленный контейнер сохраняет привязку тома. В примере `/data` внутри контейнера соответствует `$data_dir` на хосте, а резервная копия записывается в отдельный каталог.

```sh
set -e
data_volume=$(docker inspect --format '{{range .Mounts}}{{if eq .Destination "/data"}}{{.Name}}{{end}}{{end}}' menand-antispam)
test -n "$data_volume"
data_dir=$(docker volume inspect --format '{{.Mountpoint}}' "$data_volume")
umask 077
backup_dir=$(mktemp -d /var/backups/antispam.XXXXXX)
sqlite3 -readonly "$data_dir/bot.db" ".backup '$backup_dir/bot.db'"
test "$(sqlite3 "file:$backup_dir/bot.db?immutable=1" "SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('chats','events','messages');")" = 3
mkdir "$backup_dir/archive"
for file in "$data_dir"/archive/*.jsonl.zst; do
    [ -f "$file" ] || continue
    cp "$file" "$backup_dir/archive/"
done
cp .env "$backup_dir/.env"
(
    cd "$backup_dir"
    sha256sum bot.db .env > SHA256SUMS
    for file in archive/*.jsonl.zst; do
        [ -f "$file" ] || continue
        sha256sum "$file" >> SHA256SUMS
    done
)
```

Если исходной БД нет, открытие только для чтения завершится ошибкой. Проверка таблиц отсекает пустую БД, даже если SQLite считает её целостной.

После копирования запусти прежний контейнер через `docker compose start bot` и верни cron. Бэкап содержит БД SQLite с учётом WAL, завершённые архивы и защищённую копию `.env`. Если архиватор прервался после записи архива и до удаления строк, `msgtool` уберёт точные совпадения при чтении.

## Проверка копии

Храни `SHA256SUMS` вместе с копией. Проверка сверяет содержимое БД, настроек и каждого архивного файла из списка. Она обнаружит потерю целого дня при переносе копии. Для старых копий без списка проверь состав по независимому источнику до восстановления.

Сначала восстанови файлы в отдельный каталог. Переключи только проверочную копию в режим DELETE, чтобы её можно было открыть на чтение без файлов WAL и SHM. При рабочем запуске бот сам включит WAL. Подставь путь к выбранному бэкапу в `backup_dir`, если используешь новую оболочку.

```sh
set -e
(cd "$backup_dir" && sha256sum -c SHA256SUMS)
restore_dir=$(mktemp -d /tmp/antispam-restore.XXXXXX)
test "$(sqlite3 "file:$backup_dir/bot.db?immutable=1" "SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('chats','events','messages');")" = 3
cp "$backup_dir/bot.db" "$restore_dir/bot.db"
cp -R "$backup_dir/archive" "$restore_dir/archive"
test "$(sqlite3 "$restore_dir/bot.db" 'PRAGMA journal_mode=DELETE;')" = delete
test "$(sqlite3 -readonly "$restore_dir/bot.db" 'PRAGMA integrity_check;')" = ok
bin/msgtool -verify-archive -archive "$restore_dir/archive"
```

Проверка архива читает все дневные файлы без вывода сообщений. Повреждённый файл останавливает восстановление. Пустой каталог архивов допустим для новой установки.

## Восстановление в рабочий том

Для рабочего восстановления снова приостанови cron и останови сервис. Сохрани текущие файлы в томе, затем установи проверенные БД и архивы с владельцем каталога данных. Проверь выход каждой команды перед запуском сервиса.

```sh
set -eu
: "${data_dir:?Укажи каталог тома}" "${restore_dir:?Укажи каталог проверенной копии}"
bin/msgtool -verify-archive -archive "$restore_dir/archive"
data_owner=$(stat -c '%u:%g' "$data_dir")
before_restore=$(mktemp -d "$data_dir/.before-restore.XXXXXX")
for name in bot.db bot.db-wal bot.db-shm archive; do
    [ ! -e "$data_dir/$name" ] || mv "$data_dir/$name" "$before_restore/"
done
cp "$restore_dir/bot.db" "$data_dir/bot.db"
cp -R "$restore_dir/archive" "$data_dir/archive"
chown -R "$data_owner" "$data_dir/bot.db" "$data_dir/archive"
```

Проверь настройки и права доступа к рабочему `.env`. Восстанавливай его из защищённой копии только при необходимости. Запусти `docker compose start bot`, проверь готовность и верни cron. Для отката приложения сначала проверь, что предыдущий бинарь открывает копию обновлённой БД и выполняет нужные операции чтения и записи. Если схема несовместима, откатывай образ вместе с согласованной копией БД и архивов от соответствующего выпуска.

[Обновление и откат образа](operations.md) · [Запуск бота](../README.md)
