# База знаний «Металлист»

Статус: первоначальная версия
Дата: 2026-09-11

Этот каталог — канонический источник продуктовой, финансовой и технической логики. Документы разделяют подтверждённые факты, принятые архитектурные решения, проектные предложения и открытые вопросы.

## Статусы утверждений

- **Подтверждено** — прямо описано владельцем процесса или однозначно следует из источника.
- **Принято** — выбранное архитектурное решение, зафиксированное ADR.
- **Проект** — рабочее предложение, которое можно уточнять до реализации.
- **Открытый вопрос** — решение отсутствует; влияющее на деньги поведение не реализуется до ответа.

## Навигация

### Контекст и источники

- [Статусы и источники](status-and-sources.md)
- [Глоссарий](glossary.md)
- [Открытые вопросы](open-questions.md)
- [Дорожная карта](roadmap.md)

### AS IS

- [Фактический бизнес-процесс](as-is/business-process.md)
- [Роли и ответственность](as-is/roles-and-responsibilities.md)
- [Модель книги «Мотобелки»](as-is/spreadsheet-model.md)
- [Форматы входных данных](as-is/source-data-formats.md)

### TO BE

- [TG-ACCOUNTING-01: личные уведомления, подтверждение реестров и все балансы](to-be/telegram-accounting-control.md)

- [Целевой процесс](to-be/target-process.md)
- [Жизненные циклы операций](to-be/operation-lifecycle.md)
- [Модель доступа](to-be/permissions.md)
- [Карты и лимиты пополнений](to-be/cards-and-limits.md)
- [Справочники в интерфейсе](to-be/catalog-layout.md)

### Управленческий учёт

- [Принципы](accounting/principles.md)
- [План счетов](accounting/chart-of-accounts.md)
- [Правила проводок](accounting/posting-rules.md)
- [Изменение тарифа задним числом](accounting/retroactive-tariff-recalculation.md)
- [Начальные остатки](accounting/opening-balances.md)
- [Сверка](accounting/reconciliation.md)

### Архитектура

- [Контекст системы](architecture/system-context.md)
- [Доменная модель](architecture/domain-model.md)
- [Модули](architecture/modules.md)
- [Предварительная модель БД](architecture/database.md)

### Интеграции

- [Telegram](integrations/telegram.md)
- [Импорт XLSX](integrations/xlsx-import.md)
- [Объектное хранилище](integrations/object-storage.md)
- [Команды приложения](api/commands.md)
- [Ошибки API и интерфейса](api/errors.md)

### Эксплуатация и безопасность

- [Серверный поиск в выпадающих списках: выпуск 05.11.2026](operations/dropdown-search-release.md)

- [Виртуальные карты: выпуск и контроль остатков](operations/virtual-cards-release.md)

- [Telegram: массовая смена статуса карт — выпуск 01.11.2026](operations/telegram-batch-card-status-release.md)

- [Новая главная: статистика за всю историю — 28.10.2026](operations/overview-release-20261028.md)

- [Личный учетный бот sysadmin: выпуск и откат](operations/telegram-accounting-release.md)

- [Расход из наличных Telegram: выпуск 27.10.2026](operations/telegram-cash-expense-release.md)

- [Баланс в Telegram-итоге: выпуск 27.10.2026](operations/telegram-balance-release.md)

- [Порядок сообщений Telegram: исправление 26.10.2026](operations/telegram-prompt-order-release.md)

- [Разрешение исключений реестров № 5 и № 129 — 26.10.2026](operations/registry-5-129-resolution-20261026.md)

- [Восстановление исторических связей реестров — 26.10.2026](operations/historical-registry-links-20261026.md)

- [Ручной реестр оплат из карточного запроса — выпуск 26.10.2026](operations/manual-registry-link-release.md)

- [Компактный Telegram-диалог: выпуск 25.10.2026](operations/telegram-chat-comfort-release.md)

- [Исправление команд статуса карты из меню](operations/card-status-dialog-fix-release.md)

- [Личный возврат Тони мерчанту — выпуск](operations/telegram-private-repayment-release.md)

- [Telegram: передача Тони главному администратору — выпуск](operations/telegram-tony-handover-release.md)

- [Карты, дроповоды и статусы: выпуск](operations/card-lifecycle-release.md)

- [Telegram: последние 4 или 6 цифр карты](operations/telegram-card-suffix-release.md)

- [Парсер Наркомана: выпуск 09.10.2026](operations/narkoman-parser-release-20261009.md)

- [Подтверждение Telegram-перевода: выпуск](operations/telegram-transfer-confirmation-release.md)

- [Окружения](operations/environments.md)
- [Развёртывание](operations/deployment.md)
- [Новые форматы реестров Светы: выпуск](operations/sveta-formats-release.md)
- [Скрытые строки XLS Светы: исправление](operations/sveta-hidden-rows-20261002.md)
- [Выплаты дивидендов: релиз и восстановление](operations/dividend-payout-release.md)
- [Комиссия вместе со снятием: релиз и откат](operations/telegram-withdrawal-bank-fee-release.md)
- [Первая демонстрационная версия](operations/demo-v1.md)
- [Миграция запросов карт к оплате](operations/payment-request-migration.md)
- [Миграция Telegram-сборщиков](operations/telegram-collector-migration.md)
- [Миграция профилей импорта мерчантов](operations/merchant-import-profiles-migration.md)
- [Миграция ФИО и телефонов запросов карт](operations/payment-contact-migration.md)
- [Миграция ручного состава запросов карт](operations/manual-payment-request-migration.md)
- [Миграция рабочего экспорта карт](operations/production-card-request-migration.md)
- [Редактирование запросов карт](operations/card-request-edit-migration.md)
- [Сверка реестра Светы по ФИО](operations/registry-row-reconciliation-migration.md)
- [Исправление загрузки реестра 21.09.2026](operations/registry-upload-incident-20260921.md)
- [Подтверждение реестра без тарифа 21.09.2026](operations/registry-confirmation-missing-tariff-20260921.md)
- [Реквизиты входа в адресной строке](operations/credential-url-incident-20260921.md)
- [Загрузка полных номеров существующих карт](operations/card-pan-import.md)
- [Исправление номера карты операционистом](operations/card-pan-correction.md)
- [Справочник банков НСПК для новых карт](operations/nspk-bank-directory.md)
- [Общий доступ сборщиков к картам](operations/global-card-access-migration.md)
- [Переключение production на main](operations/production-cutover.md)
- [Резервное копирование](operations/backups.md)
- [Секреты и чувствительные данные](security/secrets-and-sensitive-data.md)
- [Границы доверия](security/trust-boundaries.md)
- [Аудит операций](security/audit-log.md)

### Проверка качества

- [Приёмочные сценарии](testing/acceptance-scenarios.md)
- [Финансовые инварианты](testing/accounting-invariants.md)

### Принятые решения

- [ADR-0001: Modular monolith](decisions/ADR-0001-modular-monolith.md)
- [ADR-0002: Double-entry ledger](decisions/ADR-0002-double-entry-ledger.md)
- [ADR-0003: Docs as code](decisions/ADR-0003-docs-as-code.md)
- [ADR-0004: Source → Business → Ledger](decisions/ADR-0004-three-layer-model.md)

- [Релиз истории операций по карте](operations/card-history-release.md).
- [Замена BIN-заглушек банков на банки НСПК](operations/bin-placeholder-banks-20261127.md).
- [Лимит снятий 1 000 000 ₽ всем банкам](operations/bank-withdrawal-limits-1m-20261130.md).
