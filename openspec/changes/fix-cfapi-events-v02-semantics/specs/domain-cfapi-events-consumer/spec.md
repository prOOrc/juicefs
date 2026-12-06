## MODIFIED Requirements

### Requirement: Применение FILE_WRITTEN

Для события `FILE_WRITTEN` с путём P и inode I применитель SHALL выполнять первую
сработавшую проверку: локальной записи с именем P нет или её inode отличен от I — применить
как `FILE_CREATED`; запись — plain, foreign или unknown — конфликт без мутаций, Warn,
счётчик; есть операция журнала на P — отложить по правилу журнала; size события равен size
записи и расхождение mtime не превышает 2 секунд — без действий; запись вне in-sync (есть
правки) — конфликтная копия правленной записи по требованию «Конфликтные копии», затем
создание плейсхолдера с метаданными события, как для отсутствующей записи; иначе —
`markSelfEvent(lower(rel))`, затем
`store.Update(localPath, makeFsMetadata(entry), UpdateFlagVerifyInSync|UpdateFlagDehydrate)`,
затем для pinned записи — гидратация записи (содержимое новой версии становится доступно
локально), затем `fsys.InvalidateAttr(I)`. Расхождение size при mtime в допуске и mtime
события старше локального SHALL считаться расхождением. Pinned запись SHALL обновляться до
версии события и SHALL оставаться pinned; сбой гидратации SHALL записываться Warn без отмены
обновления.

#### Scenario: Версия новее

- **WHEN** локальный own-плейсхолдер in-sync inode I имеет size S1, событие — size S2 и mtime новее более чем на 2 секунды
- **THEN** вызван `store.Update` с метаданными события и флагами `UpdateFlagVerifyInSync|UpdateFlagDehydrate` после `markSelfEvent`

#### Scenario: Без изменений

- **WHEN** size совпадает и расхождение mtime не превышает 2 секунд
- **THEN** мутаций нет

#### Scenario: Pinned

- **WHEN** запись pinned in-sync, событие новее более чем на 2 секунды
- **THEN** вызван `store.Update` с метаданными события после `markSelfEvent`, затем `store.Hydrate`
- **AND** запись остаётся pinned, счётчик `pinned` увеличен

#### Scenario: Локальная правка в полёте

- **WHEN** на P есть операция журнала
- **THEN** событие отложено, после исчезновения операции запись перечитана из меты и применено её текущее состояние

#### Scenario: Записи нет

- **WHEN** локальной записи с именем P нет
- **THEN** создан плейсхолдер с identity inode I

#### Scenario: Загрузка со старым mtime

- **WHEN** mtime события старше локального более чем на 2 секунды, size различается, запись in-sync и без операций журнала
- **THEN** вызван `store.Update` с метаданными события

#### Scenario: Pinned с правками

- **WHEN** запись pinned вне in-sync, событие несёт более новую версию
- **THEN** создана конфликтная копия правленной записи (pin уходит вместе с ней), на пути P создан плейсхолдер версии события без pinned

#### Scenario: Правки без pinned

- **WHEN** запись вне in-sync, событие несёт иную версию
- **THEN** создана конфликтная копия правленной записи, на пути P создан плейсхолдер версии события

#### Scenario: Своё эхо выгрузки

- **WHEN** запись вне in-sync, size и mtime события совпадают с локальными в пределах допуска
- **THEN** мутаций нет, конфликтной копии нет

Verified-by: TestEventsApplyFileWrittenUpdatesPlaceholder [НОВЫЙ ТЕСТ], TestEventsApplyFileWrittenNotChangedNoop [НОВЫЙ ТЕСТ], TestEventsApplyFileWrittenJournalDefers [НОВЫЙ ТЕСТ], TestEventsApplyFileWrittenMissingAsCreated [НОВЫЙ ТЕСТ], TestEventsApplyFileWrittenOlderMtimeApplied [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyFileWrittenPinnedUpdatesAndHydrates [ЗАМЕНЯЕТ TestEventsApplyFileWrittenPinnedSkip, fix-cfapi-events-v02-semantics]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyFileWrittenDirtyConflictCopy [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyFileWrittenOwnUploadEchoNoConflict [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics]

### Requirement: Применение FILE_CREATED

Для события `FILE_CREATED` с путём P и inode I применитель SHALL выполнять первую
сработавшую проверку: записи с именем P нет — `markSelfEvent`, `createEntry` с identity
inode I и флагами MARK_IN_SYNC|DEHYDRATE, `InvalidateEntry(parent, name)`; plain-файл —
конфликт без мутаций; own-плейсхолдер с inode I — без действий; есть операция журнала на P —
отложить до исчезновения операции, затем перечитать запись из меты и применить её текущее
состояние; own-плейсхолдер с другим inode, старый in-sync (pinned или нет) — identity-first
замена: удалить старый файл, удалить его запись индекса, создать новый; own-плейсхолдер с
другим inode, старый с правками — конфликтная копия старой записи по требованию
«Конфликтные копии», затем та же замена; foreign или unknown — конфликт. Отказ создания
конфликтной копии SHALL оставлять событие конфликтом без мутаций.

#### Scenario: Имя свободно

- **WHEN** записи с именем P нет
- **THEN** создан плейсхолдер с identity inode I, мутации предшествует `markSelfEvent`

#### Scenario: Plain-файл с именем

- **WHEN** по пути P существует plain-файл
- **THEN** файл не изменён и не удалён, записан Warn, счётчик конфликтов увеличен

#### Scenario: Тот же inode

- **WHEN** по пути P own-плейсхолдер с inode I
- **THEN** мутаций нет

#### Scenario: Другой inode, старый чистый

- **WHEN** по пути P own-плейсхолдер in-sync (pinned или нет), без операций журнала, inode отличен от I
- **THEN** на диске одна запись с identity inode I, запись индекса содержит inode I

#### Scenario: Другой inode, старый с правками

- **WHEN** по пути P own-плейсхолдер вне in-sync, inode отличен от I
- **THEN** создана конфликтная копия старой записи, на диске одна запись с identity inode I

#### Scenario: Операция журнала на имя

- **WHEN** на P есть операция журнала
- **THEN** событие отложено; после завершения операции применено состояние записи из меты

#### Scenario: Не удалось создать копию

- **WHEN** у старой записи с правками конфликтная копия не создана
- **THEN** мутаций нет, записан Warn, счётчик конфликтов увеличен

Verified-by: TestEventsApplyFileCreatedCreatesPlaceholder [НОВЫЙ ТЕСТ], TestEventsApplyFileCreatedPlainConflictSkip [НОВЫЙ ТЕСТ], TestEventsApplyFileCreatedSameInodeNoop [НОВЫЙ ТЕСТ], TestEventsApplyFileCreatedIdentityFirstReplace [НОВЫЙ ТЕСТ], TestEventsApplyFileCreatedDeferredByJournal [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyFileCreatedDirtyOldConflictCopy [ЗАМЕНЯЕТ TestEventsApplyFileCreatedDirtyOldConflict, fix-cfapi-events-v02-semantics]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyConflictCopyFailureKeepsLocal [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics]

### Requirement: Применение FILE_DELETED

Для события `FILE_DELETED` с путём P и inode I применитель SHALL выполнять первую
сработавшую проверку: записи нет — без действий; inode I ненулевой и отличен от inode
записи — skip, Warn, счётчик конфликтов (по пути находится другой файл); own-плейсхолдер
in-sync (pinned или нет) без операций журнала — `markSelfEvent`, удалить файл, удалить
запись индекса, `InvalidateEntry(parent, name)`; есть правки, есть операция журнала, plain
или foreign — skip, Warn, счётчик; удаление вернуло ошибку класса busy — отложить.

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

#### Scenario: Pinned файл

- **WHEN** P — own-плейсхолдер in-sync pinned без операций журнала
- **THEN** файл удалён, запись индекса удалена

Verified-by: TestEventsApplyFileDeletedRemovesPlaceholder [НОВЫЙ ТЕСТ], TestEventsApplyFileDeletedDirtySkip [НОВЫЙ ТЕСТ], TestEventsApplyFileDeletedMissingNoop [НОВЫЙ ТЕСТ], TestEventsApplyFileDeletedBusyDefers [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsIdentityMismatchSkips [fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsFileDeletedEchoSuppressedInIngest [fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyFileDeletedPinnedRemoves [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics]

### Requirement: Применение FILE_RENAMED

Для события `FILE_RENAMED` с путём N, `old_path` O и inode I применитель SHALL выполнять
первую сработавшую проверку: O пуст, записи по O нет или inode записи по O отличен от
ненулевого I — применить как `FILE_CREATED` с путём N; есть операция журнала на O или N —
skip, Warn, счётчик, запись остаётся на пути O; запись по O вне in-sync (есть правки) — skip,
Warn, счётчик: запись остаётся на пути O и выгружается по нему; N занято записью plain или
foreign — skip, Warn, счётчик; N занято own-плейсхолдером с правками — конфликтная копия
записи-цели по требованию «Конфликтные копии», затем перенос; N занято чистым
own-плейсхолдером (in-sync, pinned или нет, без операций журнала) — удалить цель (файл, затем
запись индекса) и продолжить; иначе — `markSelfEvent` для O и N, запомнить пару (O, N) как
собственный перенос, `os.Rename` из O в N (identity записи сохраняется), восстановить
in-sync записи, `indexAfterBackendRename(O, N)`, `InvalidateEntry` для старых родителя и
имени и для новых, `InvalidateAttr(inode)`; удаление цели или перенос вернули ошибку класса
busy — отложить. Запись, бывшая in-sync до переноса, SHALL оставаться in-sync после него:
если состояние записи после переноса — вне in-sync, применитель SHALL повторно поставить
in-sync (`store.SetInSync`).

#### Scenario: Перенос с сохранением identity

- **WHEN** O — own-плейсхолдер in-sync, N свободно
- **THEN** файл находится по пути N с прежней identity, запись индекса перенесена на N, на O записи нет

#### Scenario: Старого нет

- **WHEN** записи по O нет
- **THEN** создан плейсхолдер по пути N с identity inode события

#### Scenario: Новое имя занято

- **WHEN** по пути N существует plain-файл или foreign-запись
- **THEN** мутаций нет, записан Warn, запись остаётся на пути O

#### Scenario: Новое имя занято чистым плейсхолдером

- **WHEN** по пути N — own-плейсхолдер in-sync (pinned или нет), без операций журнала, отличный от источника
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

#### Scenario: Pinned источник

- **WHEN** O — own-плейсхолдер in-sync pinned, N свободно
- **THEN** файл находится по пути N, оставаясь pinned, запись индекса перенесена на N

#### Scenario: Правленная цель

- **WHEN** по пути N — own-плейсхолдер вне in-sync, O — own-плейсхолдер in-sync
- **THEN** создана конфликтная копия записи-цели, источник перенесён на N

#### Scenario: Правленный источник

- **WHEN** O — own-плейсхолдер вне in-sync
- **THEN** мутаций нет, записан Warn, запись остаётся на пути O

Verified-by: TestEventsApplyFileRenamedPreservesIdentity [НОВЫЙ ТЕСТ], TestEventsApplyFileRenamedOldMissingCreatesNew [НОВЫЙ ТЕСТ], TestEventsApplyFileRenamedTargetBusyOrJournaledSkip [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsIdentityMismatchSkips [fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsFileRenamedOverCleanGhost [fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsFileRenamedKeepsInSync [fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsFileRenamedEchoSuppressedInIngest [fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyFileRenamedPinnedSourceMoves [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyFileRenamedDirtyTargetConflictCopy [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyFileRenamedDirtySourceStays [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics]

### Requirement: Применение DIR_DELETED

Для события `DIR_DELETED` с путём P и inode I применитель SHALL: если P не существует — без
действий; если inode I ненулевой и отличен от inode записи — skip, Warn, счётчик конфликтов;
если P пуст локально и нет операций журнала с путём под P — `markSelfEvent`, удалить
каталог (pinned или нет), удалить запись индекса, `InvalidateEntry(parent, name)`; если P
непуст и каждая локальная запись в нём — own-плейсхолдер с отложенным удалением — отложить;
иначе — skip, Warn, счётчик.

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

#### Scenario: Pinned каталог

- **WHEN** P — пустой own-каталог pinned без операций журнала под ним
- **THEN** каталог удалён, запись индекса удалена

Verified-by: TestEventsApplyDirDeletedRemovesEmptyDir [НОВЫЙ ТЕСТ], TestEventsApplyDirDeletedNonEmptySkip [НОВЫЙ ТЕСТ], TestEventsApplyDirDeletedDefersBehindBusyChildren [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsIdentityMismatchSkips [fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsDirDeletedEchoSuppressedInIngest [fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyDirDeletedPinnedRemoves [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics]

### Requirement: Применение DIR_MOVED

Для события `DIR_MOVED` с путём N, `old_path` O и inode I применитель SHALL выполнять первую
сработавшую проверку: O пуст, записи по O нет или inode записи по O отличен от ненулевого
I — применить как `DIR_CREATED` с путём N; O и N существуют локально и inode записи N
совпадает с I — N считать авторитетным и удалить поддерево O (включая pinned записи в нём),
если под O нет операций журнала и нет занятых дескрипторов, иначе skip, Warn; O и N
существуют, но N — другой каталог (записи индекса N нет или её inode отличен от I) — skip,
Warn, счётчик конфликтов; O существует, N нет, под O есть операция журнала — skip, Warn,
счётчик; иначе — достроить отсутствующие родительские каталоги N, `markSelfEvent` для O и
N, запомнить пару (O, N) как собственный перенос, `os.Rename` из O в N,
`indexAfterBackendDirRename(O, N)`, `InvalidateEntry` для старых и новых родителя и имени,
`InvalidateAttr(inode)`; перенос вернул ошибку класса busy — отложить.

#### Scenario: Перенос каталога

- **WHEN** O существует, N свободно, под O нет операций журнала
- **THEN** поддерево находится по пути N с прежними identity детей, записи индекса перенесены на префикс N, под O нет записей индекса

#### Scenario: Новое поддерево уже построено

- **WHEN** O и N существуют, запись индекса N имеет inode события, под O нет операций журнала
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

#### Scenario: Pinned в старом поддереве

- **WHEN** O и N существуют, запись индекса N имеет inode события, под O нет операций журнала, но есть pinned записи
- **THEN** поддерево O удалено, N не изменён

Verified-by: TestEventsApplyDirMovedRenamesTreeAndMigratesIndex [НОВЫЙ ТЕСТ], TestEventsApplyDirMovedNewExistsCleansOld [НОВЫЙ ТЕСТ], TestEventsApplyDirMovedJournaledSkip [НОВЫЙ ТЕСТ], TestEventsApplyDirMovedBusyDefers [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsIdentityMismatchSkips [fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsDirMovedEchoSuppressedInIngest [существующий тест]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyDirMovedPinnedOldSubtreeRemoved [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics]

### Requirement: Инварианты применителя

Применитель SHALL соблюдать: plain-файл не перезаписывается и не удаляется; запись с
невыгруженными правками (вне in-sync) не перезаписывается и не удаляется — её правки
сохраняются конфликтной копией (требование «Конфликтные копии») либо запись остаётся на
месте; состояние pinned SHALL NOT препятствовать серверным изменениям: удаление, обновление
содержимого и перенос применяются к чистым pinned-записям наравне с прочими, а после
обновления содержимого pinned-запись SHALL оставаться pinned; in-sync не присваивается записи
с правками; при несовпадении inode решение принимает identity — перед разрушающей или
перемещающей мутацией inode события (если он ненулевой) SHALL совпадать с inode локальной
записи; используются только существующие примитивы (`createEntry`, `store.Update`,
`store.SetInSync`, `store.Revert`, `store.Hydrate`, `os.Remove`, `os.Rename`, операции
индекса, `markSelfEvent`, `markSelfRename`, чтение и запись обычного файла для конфликтной
копии, инвалидаторы `fs.FileSystem`); в журнал выгрузки не пишется ни одна операция; каждая
мутация предваряется `markSelfEvent`, а после её завершения окно супрессии SHALL
переводставляться; путь мутации SHALL записываться в журнал касаний до начала мутации;
перенос SHALL запоминать пару путей для опознания эха; после применения вызываются
`InvalidateEntry` и `InvalidateAttr`; при удалении файл удаляется раньше записи индекса;
путь события с компонентом `..` или выходящий за root игнорируется со счётчиком; поле
`xattrs` не применяется.

#### Scenario: Журнал выгрузки не затронут

- **WHEN** применены события всех семи типов по чистым записям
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

#### Scenario: Pinned не блокирует

- **WHEN** доставлены удаление, запись и перенос чистых pinned-записей
- **THEN** все три события применены, ни одно не пропущено по признаку pinned

#### Scenario: Конфликтная копия вне очереди применителя

- **WHEN** применитель создал конфликтную копию правленной записи
- **THEN** применитель не ставил её в очередь выгрузки и не писал операций журнала; копия — обычный файл, подлежащий выгрузке существующим механизмом

Verified-by: TestEventsApplierNeverWritesUploadJournal [НОВЫЙ ТЕСТ], TestEventsMutationsSuppressSelfEvents [НОВЫЙ ТЕСТ], TestEventsCacheInvalidationAfterApply [НОВЫЙ ТЕСТ], TestEventsPathOutsideRootIgnored [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsIdentityMismatchSkips [fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsSuppressionRearmedAfterMutation [fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyFileDeletedPinnedRemoves [fix-cfapi-events-v02-semantics]

### Requirement: Отложенные события

Отложенное событие SHALL храниться в очереди отложенных с ключом — путём в нижнем
регистре; новое событие с тем же ключом SHALL заменять отложенное и сбрасывать паузу
повторов. Повторная проверка SHALL выполняться с нарастающей паузой: 1 секунда, 2, 4, 8,
16, далее 32 секунды. Срок отложения SHALL составлять 60 секунд для причины busy и 60
секунд для причины journal; по истечении срока событие SHALL сниматься с отложения с Warn и
счётчиком. Очередь отложенных SHALL существовать только в памяти процесса и SHALL NOT
сохраняться между запусками. При освобождении запись SHALL перечитываться из меты и
применяться её текущее состояние; удаление SHALL выполняться только при отсутствии записи в
мете. Отложенные события SHALL NOT блокировать применение последующих событий и SHALL NOT
удерживать продвижение курсора.

#### Scenario: Busy-таймаут

- **WHEN** дескриптор не освобождён 60 секунд
- **THEN** событие снято, мутаций нет, Warn, счётчик

#### Scenario: Новое событие заменяет отложенное

- **WHEN** на пути с отложенным `FILE_DELETED` доставлен `FILE_CREATED`
- **THEN** в очереди отложенных одна запись для этого пути, пауза повтора — 1 секунда

#### Scenario: Перечитывание из меты

- **WHEN** отложенное по журналу `FILE_CREATED` освобождено
- **THEN** состояние взято из Lookup меты, а не из полей события

#### Scenario: Таймаут ожидания журнала

- **WHEN** операция журнала на пути держится 60 секунд
- **THEN** событие снято с отложения, мутаций нет, Warn, счётчик

#### Scenario: Нарастающая пауза

- **WHEN** отложенное событие шесть раз подряд откладывается снова
- **THEN** паузы между попытками равны 1, 2, 4, 8, 16, 32 секундам

#### Scenario: Очередь не переживает рестарт

- **WHEN** процесс остановлен с непустой очередью отложенных и запущен снова
- **THEN** очередь отложенных пуста; неприменённые события повторяются по сохранённому курсору

Verified-by: TestEventsBusyDeferralTimesOut [НОВЫЙ ТЕСТ], TestEventsDeferredCoalescesByPath [НОВЫЙ ТЕСТ], TestEventsDeferredRereadsFromMeta [НОВЫЙ ТЕСТ]
Verified-by: TestEventsDeferredBackoffAndDeadline [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics]

### Requirement: Периодический reconciliation-walk

При включённой подписке полный обход SHALL запускаться через 24 часа после окончания
предыдущего полного обхода плюс джиттер от 0 до 30 минут, в любой день и час. Если обход
уже выполняется — повторно проверяться через 1 час. Периодический обход SHALL выполняться
тем же кодом, что и стартовый полный обход, и SHALL применять правило согласования
обхода с применителем capability `domain-cfapi-provider`.

#### Scenario: Планирование

- **WHEN** полный обход завершился в понедельник 20:00:00 UTC
- **THEN** следующий назначен на вторник 20:00:00–20:30:00 UTC

#### Scenario: Попадание в окно

- **WHEN** предыдущий обход завершился в четверг 09:30:00 UTC — момент, который прежде считался окном пик-часов
- **THEN** переноса нет: следующий назначен на пятницу 09:30:00–10:00:00 UTC

#### Scenario: Обход уже идёт

- **WHEN** сработал таймер и `RunWalk` вернул `ErrWalkRunning`
- **THEN** повторная проверка через 1 час, второй обход не запущен

Verified-by: TestEventsReconcileScheduledEvery24h [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_walk_test.go::TestEventsWalkNotDeferredByFormerPeakWindow [ЗАМЕНЯЕТ TestEventsReconcileDeferredByPeakHours, fix-cfapi-events-v02-semantics]

### Requirement: Смена поколения полномочий

При уведомлении от клиента меты о смене поколения полномочий подписчик SHALL отменить
текущий стрим, открыть новый с применённым курсором без задержки backoff и
запланировать полный обход с причиной `authz` с учётом лимита 10 минут. Стрим,
завершённый с `PermissionDenied`, SHALL переводить канал в `degraded` с причиной
`permission`.

#### Scenario: Переустановка подписки

- **WHEN** колбэк смены поколения вызван при открытом стриме
- **THEN** старый стрим отменён, новый открыт с применённым курсором, без задержки backoff, запланирован полный обход с причиной `authz`

#### Scenario: Право отозвано

- **WHEN** стрим завершён с `PermissionDenied` «events: permission revoked»
- **THEN** состояние `degraded` с причиной `permission`

Verified-by: TestAuthzGenerationChangeInvokesHook [НОВЫЙ ТЕСТ, pkg/meta], TestEventsAuthzGenerationChangeResubscribes [НОВЫЙ ТЕСТ]

## ADDED Requirements

### Requirement: Конфликтные копии

Когда событие требует заменить или удалить own-плейсхолдер с невыгруженными правками (вне in-sync), применитель SHALL сначала создать конфликтную копию: содержимое правленной записи SHALL переноситься под новым именем того же каталога — `<имя без расширения> (conflict YYYY-MM-DD HH-MM)<расширение>`, где дата и время — локальное время модификации правленной записи. При занятом таком имени SHALL использоваться ближайший свободный суффикс ` (2)`, ` (3)` и далее перед расширением. Конфликтная копия SHALL быть обычным файлом (не плейсхолдером) с тем же содержимым: её выгрузка выполняется существующим механизмом выгрузки, применитель SHALL NOT ставить её в очередь выгрузки и SHALL NOT писать для неё операции журнала. После создания копии исходная запись SHALL заменяться состоянием события. При невозможности создать копию событие SHALL пропускаться со skip, Warn и счётчиком, правленная запись SHALL оставаться без изменений.

#### Scenario: Имя конфликтной копии

- **WHEN** правленная запись `doc.txt` имеет локальное время модификации 2026-12-07 11:30
- **THEN** копия названа `doc (conflict 2026-12-07 11-30).txt` в том же каталоге

#### Scenario: Занятое имя

- **WHEN** имя `doc (conflict 2026-12-07 11-30).txt` уже занято
- **THEN** копия названа `doc (conflict 2026-12-07 11-30) (2).txt`

#### Scenario: Копия — обычный файл

- **WHEN** конфликтная копия создана
- **THEN** по её пути находится обычный файл с содержимым правленной записи, у исходного имени — запись состояния события

#### Scenario: Отказ создания копии

- **WHEN** конфликтную копию создать не удалось
- **THEN** событие пропущено со skip и Warn, правленная запись не изменена

#### Scenario: Конфликтная копия в read-only

- **WHEN** serve запущен с `--read-only` и событие требует заменить правленную запись
- **THEN** конфликтная копия создана локально, очередь выгрузки не изменилась

Verified-by: pkg/cfprovider/events_conflict_test.go [НОВЫЙ ФАЙЛ]::TestConflictName [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_conflict_test.go [НОВЫЙ ФАЙЛ]::TestConflictNameCollision [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyFileWrittenDirtyConflictCopy [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyConflictCopyFailureKeepsLocal [НОВЫЙ ТЕСТ]

## REMOVED Requirements

### Requirement: Окно пик-часов

**Reason**: решение владельца B0 v0.2 № 8 — FR-PH снят: пик-часы не являются продуктовым требованием. Окно переносило автоматические полные обходы, повторные синхронизации и обход по смене полномочий на четыре часа каждый будний день (06:00–10:00 UTC), из-за чего предохранитель периодического обхода систематически запаздывал.

**Migration**: переносы по окну и поле `peak_deferred` строки `[events] resync …` удаляются вместе с кодом окна. Настройки для окна не существовало (константы и поля `EventsConfig` без CLI-флагов), миграции конфигурации нет. Приложение agio-drive поле `peak_deferred` не разбирает.
