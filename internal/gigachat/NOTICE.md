# russian_trusted_root_ca.pem

Корневой сертификат «Russian Trusted Root CA» НУЦ Минцифры РФ (публичный,
notAfter: 2032-02-27). Скачан с официального источника Госуслуг
(https://www.gosuslugi.ru/crt → https://gu-st.ru/content/lending/russian_trusted_root_ca_pem.crt).

Клиент GigaChat использует этот сертификат для проверки цепочек доверия
НУЦ Минцифры при подключении к `ngw.devices.sberbank.ru` и `api.giga.chat`.
Сертификат вшивается в бинарь через `go:embed` и добавляется к системному
пулу корней только в HTTP-клиенте этого пакета.
