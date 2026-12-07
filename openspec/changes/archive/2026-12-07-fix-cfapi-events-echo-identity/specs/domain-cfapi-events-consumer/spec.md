## MODIFIED Requirements

### Requirement: Применение FILE_DELETED

Для события `FILE_DELETED` с путём P и inode I применитель SHALL выполнять первую
сработавшую проверку: записи нет — без действий; inode I ненулевой и отличен от inode
записи — skip, Warn, счётчик конфликтов (по пути находится другой файл); own-плейсхолдер
in-sync, не pinned, без операций журнала — `markSelfEvent`, удалить файл, удалить запись
индекса, `InvalidateEntry(parent, name)`; есть правки, запись pinned, есть операция журнала,
plain или foreign — skip, Warn, счётчик; удаление вернуло ошибку класса busy — отложить.

#### Scenario: Чистый плейсхолдер

- **WHEN** P — own-плейсхолдер in-sync без операций журнала
- **THEN** файл удалён, запись индекса удалена, мутации предшествует `markSelfEvent`

#### Scenario: Локальная правка

- **WHEN** P — плейсхолдер вне in-sync
- **THEN** файл не удалён, записан Warn

#### Scenario: Записи нет

- **WHEN** локальной записи с именем P нет
- **THEN** мутаций нет

#### Scenario: Файл занят

- **WHEN** удаление вернуло ошибку класса busy
- **THEN** событие отложено, при освобождении дескриптора файл удалён

#### Scenario: Другой файл по пути

- **WHEN** по P находится own-плейсхолдер с inode 700, событие `FILE_DELETED` несёт inode 701
- **THEN** мутаций нет, записан Warn, счётчик конфликтов увеличен
- **AND** событие с нулевым inode применяется по пути как прежде

Verified-by: TestEventsApplyFileDeletedRemovesPlaceholder [НОВЫЙ ТЕСТ], TestEventsApplyFileDeletedDirtySkip [НОВЫЙ ТЕСТ], TestEventsApplyFileDeletedMissingNoop [НОВЫЙ ТЕСТ], TestEventsApplyFileDeletedBusyDefers [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsIdentityMismatchSkips [НОВЫЙ ТЕСТ, fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsFileDeletedEchoSuppressedInIngest [НОВЫЙ ТЕСТ, fix-cfapi-events-echo-identity]

### Requirement: Применение FILE_RENAMED

Для события `FILE_RENAMED` с путём N, `old_path` O и inode I применитель SHALL выполнять
первую сработавшую проверку: O пуст, записи по O нет или inode записи по O отличен от
ненулевого I — применить как `FILE_CREATED` с путём N; N занято записью, не являющейся
чистым own-плейсхолдером (plain, foreign, с правками, pinned, с операцией журнала), есть
операция журнала на O, запись по O pinned или вне in-sync — skip, Warn, счётчик, запись
остаётся на пути O; N занято чистым own-плейсхолдером (in-sync, не pinned, без операций
журнала) — удалить цель (файл, затем запись индекса) и продолжить; иначе — `markSelfEvent`
для O и N, запомнить пару (O, N) как собственный перенос, `os.Rename` из O в N (identity
записи сохраняется), восстановить in-sync записи, `indexAfterBackendRename(O, N)`,
`InvalidateEntry` для старых родителя и имени и для новых, `InvalidateAttr(inode)`; удаление
цели или перенос вернули ошибку класса busy — отложить. Запись, бывшая in-sync до переноса,
SHALL оставаться in-sync после него: если состояние записи после переноса — вне in-sync,
применитель SHALL повторно поставить in-sync (`store.SetInSync`).

#### Scenario: Перенос с сохранением identity

- **WHEN** O — own-плейсхолдер in-sync, N свободно
- **THEN** файл находится по пути N с прежней identity, запись индекса перенесена на N, на O записи нет

#### Scenario: Старого нет

- **WHEN** записи по O нет
- **THEN** создан плейсхолдер по пути N с identity inode события

#### Scenario: Новое имя занято

- **WHEN** по пути N существует запись, не являющаяся чистым own-плейсхолдером (plain-файл, запись с правками, pinned или с операцией журнала)
- **THEN** мутаций нет, записан Warn, запись остаётся на пути O

#### Scenario: Новое имя занято чистым плейсхолдером

- **WHEN** по пути N — own-плейсхолдер in-sync, не pinned, без операций журнала, отличный от источника
- **THEN** цель удалена (файл, затем запись индекса), источник перенесён на N, в индексе inode источника указывает на N, записи цели нет

#### Scenario: По старому пути другой файл

- **WHEN** по O находится own-плейсхолдер с inode, отличным от ненулевого inode события
- **THEN** запись по O не тронута, событие применено как `FILE_CREATED` с путём N

#### Scenario: In-sync сохраняется после переноса

- **WHEN** после выполненного применителем переноса состояние записи — own вне in-sync
- **THEN** `store.SetInSync` вызван ровно один раз по новому пути

#### Scenario: Эхо переноса применителя

- **WHEN** после переноса применителем фильтр доставляет уведомление о переименовании с парой путей (O, N)
- **THEN** обращений к backend нет, журнал операций пуст, запись индекса остаётся на N

Verified-by: TestEventsApplyFileRenamedPreservesIdentity [НОВЫЙ ТЕСТ], TestEventsApplyFileRenamedOldMissingCreatesNew [НОВЫЙ ТЕСТ], TestEventsApplyFileRenamedTargetBusyOrJournaledSkip [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsIdentityMismatchSkips [НОВЫЙ ТЕСТ, fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsFileRenamedOverCleanGhost [НОВЫЙ ТЕСТ, fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsFileRenamedKeepsInSync [НОВЫЙ ТЕСТ, fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsFileRenamedEchoSuppressedInIngest [НОВЫЙ ТЕСТ, fix-cfapi-events-echo-identity]

### Requirement: Применение DIR_DELETED

Для события `DIR_DELETED` с путём P и inode I применитель SHALL: если P не существует — без
действий; если inode I ненулевой и отличен от inode записи — skip, Warn, счётчик конфликтов;
если P пуст локально и нет операций журнала с путём под P — `markSelfEvent`, удалить
каталог, удалить запись индекса, `InvalidateEntry(parent, name)`; если P непуст и каждая
локальная запись в нём — own-плейсхолдер с отложенным удалением — отложить; иначе — skip,
Warn, счётчик.

#### Scenario: Пустой каталог

- **WHEN** P пуст и под P нет операций журнала
- **THEN** каталог удалён, запись индекса удалена

#### Scenario: Содержит локальное

- **WHEN** в P есть plain-файл
- **THEN** каталог не удалён, записан Warn

#### Scenario: Дети ждут закрытия

- **WHEN** в P один own-плейсхолдер с отложенным по busy удалением
- **THEN** событие отложено; после удаления ребёнка каталог удалён

#### Scenario: Другой каталог по пути

- **WHEN** по P находится own-каталог с inode, отличным от ненулевого inode события
- **THEN** мутаций нет, записан Warn, счётчик конфликтов увеличен

Verified-by: TestEventsApplyDirDeletedRemovesEmptyDir [НОВЫЙ ТЕСТ], TestEventsApplyDirDeletedNonEmptySkip [НОВЫЙ ТЕСТ], TestEventsApplyDirDeletedDefersBehindBusyChildren [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsIdentityMismatchSkips [НОВЫЙ ТЕСТ, fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsDirDeletedEchoSuppressedInIngest [НОВЫЙ ТЕСТ, fix-cfapi-events-echo-identity]

### Requirement: Применение DIR_MOVED

Для события `DIR_MOVED` с путём N, `old_path` O и inode I применитель SHALL выполнять первую
сработавшую проверку: O пуст, записи по O нет или inode записи по O отличен от ненулевого
I — применить как `DIR_CREATED` с путём N; O и N существуют локально и inode записи N
совпадает с I — N считать авторитетным и удалить поддерево O, если под O нет операций
журнала, нет pinned записей и нет занятых дескрипторов, иначе skip, Warn; O и N существуют,
но N — другой каталог (записи индекса N нет или её inode отличен от I) — skip, Warn,
счётчик конфликтов; O существует, N нет, под O есть операция журнала — skip, Warn, счётчик;
иначе — достроить отсутствующие родительские каталоги N, `markSelfEvent` для O и N,
запомнить пару (O, N) как собственный перенос, `os.Rename` из O в N,
`indexAfterBackendDirRename(O, N)`, `InvalidateEntry` для старых и новых родителя и имени,
`InvalidateAttr(inode)`; перенос вернул ошибку класса busy — отложить.

#### Scenario: Перенос каталога

- **WHEN** O существует, N свободно, под O нет операций журнала
- **THEN** поддерево находится по пути N с прежними identity детей, записи индекса перенесены на префикс N, под O нет записей индекса

#### Scenario: Новое поддерево уже построено

- **WHEN** O и N существуют, запись индекса N имеет inode события, под O нет операций журнала и pinned
- **THEN** поддерево O удалено, N не изменён

#### Scenario: Под старым есть журнал

- **WHEN** под O есть операция журнала
- **THEN** мутаций нет, записан Warn

#### Scenario: Дескрипторы заняты

- **WHEN** `os.Rename` вернул ошибку класса busy
- **THEN** событие отложено, при освобождении дескрипторов перенос выполнен

#### Scenario: Другой каталог по пути

- **WHEN** по O или по N находится own-каталог с inode, отличным от ненулевого inode события
- **THEN** этот каталог не тронут: в первом случае событие применено как `DIR_CREATED` с путём N, во втором — мутаций нет, Warn, счётчик конфликтов

Verified-by: TestEventsApplyDirMovedRenamesTreeAndMigratesIndex [НОВЫЙ ТЕСТ], TestEventsApplyDirMovedNewExistsCleansOld [НОВЫЙ ТЕСТ], TestEventsApplyDirMovedJournaledSkip [НОВЫЙ ТЕСТ], TestEventsApplyDirMovedBusyDefers [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsIdentityMismatchSkips [НОВЫЙ ТЕСТ, fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsDirMovedEchoSuppressedInIngest [существующий тест]

### Requirement: Инварианты применителя

Применитель SHALL соблюдать: plain-файл не перезаписывается и не удаляется; запись
pinned не мутируется; in-sync не присваивается записи с правками; при несовпадении
inode решение принимает identity — перед разрушающей или перемещающей мутацией inode
события (если он ненулевой) SHALL совпадать с inode локальной записи; используются только
существующие примитивы (`createEntry`, `store.Update`, `store.SetInSync`, `os.Remove`,
`os.Rename`, операции индекса, `markSelfEvent`, `markSelfRename`, инвалидаторы
`fs.FileSystem`); в журнал выгрузки не пишется ни одна операция; каждая мутация
предваряется `markSelfEvent`, а после её завершения окно супрессии SHALL переводставляться;
путь мутации SHALL записываться в журнал касаний до начала мутации; перенос SHALL
запоминать пару путей для опознания эха; после применения вызываются `InvalidateEntry` и
`InvalidateAttr`; при удалении файл удаляется раньше записи индекса; путь события с
компонентом `..` или выходящий за root игнорируется со счётчиком; поле `xattrs` не
применяется.

#### Scenario: Журнал выгрузки не затронут

- **WHEN** применены события всех семи типов
- **THEN** число операций журнала выгрузки не изменилось

#### Scenario: Супрессия самособытий

- **WHEN** применена любая мутация по пути P
- **THEN** `markSelfEvent` вызван для P до мутации

#### Scenario: Инвалидация кэшей

- **WHEN** применён `FILE_CREATED`
- **THEN** вызван `fs.InvalidateEntry` с родителем и именем события

#### Scenario: Путь за пределами root

- **WHEN** событие содержит `path = "/../x"`
- **THEN** мутаций нет, счётчик невалидных путей увеличен

#### Scenario: Сверка идентичности

- **WHEN** доставлены `FILE_DELETED`, `DIR_DELETED`, `FILE_RENAMED`, `DIR_MOVED` с ненулевым inode, отличным от inode локальной записи по пути
- **THEN** ни одна локальная запись не удалена и не перенесена, счётчик конфликтов увеличен на четыре

#### Scenario: Окно после мутации

- **WHEN** мутация применителя завершилась через 9 секунд после `markSelfEvent`
- **THEN** через 6 секунд после завершения мутации путь всё ещё подавлен

#### Scenario: Эхо собственных мутаций

- **WHEN** применитель удалил файл или каталог, перенёс файл или каталог, и фильтр доставил уведомления об этих операциях
- **THEN** в backend не ушло ни одного удаления или переименования, журнал операций пуст

Verified-by: TestEventsApplierNeverWritesUploadJournal [НОВЫЙ ТЕСТ], TestEventsMutationsSuppressSelfEvents [НОВЫЙ ТЕСТ], TestEventsCacheInvalidationAfterApply [НОВЫЙ ТЕСТ], TestEventsPathOutsideRootIgnored [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsIdentityMismatchSkips [НОВЫЙ ТЕСТ, fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsSuppressionRearmedAfterMutation [НОВЫЙ ТЕСТ, fix-cfapi-events-echo-identity]
