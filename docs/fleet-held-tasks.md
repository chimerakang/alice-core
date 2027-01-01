# Fleet：已建立、暫不排程的任務（held）

嵌入方有時要先把任務建立起來，等某個條件成立才開工，例如前置 issue 尚未完成。`fleet` 為此提供正式的任務狀態 `fleet.StatusHeld`（`"held"`）。嵌入方不需要、也不應該直接寫入 `fleet_tasks`。

## 設計決定

1. **新增正式狀態，而不是 `queued` 加旗標。** `queued` 因此一律代表「可執行的排隊」，所有依狀態判斷的地方都有明確答案。`held` 只能在建立時進入（一次性的遷移除外），之後只有兩個出口：解除（`queued`）與取消（`cancelled`）。
2. **由嵌入方判斷何時解除。** alice-core 只提供建立、更新、解除，不輪詢，也不解讀保留的內容。
3. **不需要搬移資料。** 升級時只在 `fleet_tasks` 增加三個有預設值的欄位。降版的行為見下文。

## 使用方式

```go
cmd := &fleet.Commander{Store: store, Scheduler: sched}

// 建立。created 為 false 時，回傳的是這個來源既有的未結束任務。
task, created, err := cmd.Hold(ctx, actor, fleet.HoldRequest{
    Task: fleet.NewTask{ProjectID: "app", Goal: goal, Source: fleet.Source{Kind: fleet.SourceIssue, IssueNumber: 312}},
    Hold: fleet.Hold{Reason: "waiting on #309", Data: json.RawMessage(`{"blockers":[{"issue":309,"state":"open"}]}`)},
})

// 每次檢查後更新。內容沒變時只更新 CheckedAt，不寫事件。
task, err = store.UpdateHold(ctx, task.ID, fleet.Hold{Reason: reason, Data: data})

// 解除，並在同一個交易內換上重新讀取的內容。
task, err = cmd.Release(ctx, actor, task.ID, fleet.Release{
    Reason: "dependencies met",
    Goal:   &newGoal, // Model、Priority、Budget 亦可；nil 表示不變
    Events: []fleet.NewEvent{{Type: fleet.EventIssueLinked, Payload: link}},
})

// 查詢
store.ListTasks(ctx, fleet.TaskFilter{Statuses: []fleet.Status{fleet.StatusHeld}})
store.ListTasks(ctx, fleet.TaskFilter{Hold: &fleet.HoldFilter{Field: "issue", Value: "309"}}) // 被 #309 擋住的任務
```

`Commander.Hold` 與 `Commander.Release` 會寫入稽核紀錄，`Release` 成功後會喚醒排程器。不需要稽核時可以直接用 `Store.CreateHeldTask` 與 `Store.ReleaseTask`，後者之後請自行呼叫 `Scheduler.Kick`，否則等下一次輪詢。

- **讀取。** `Task.Hold` 在 `held` 時有值（`Reason`、`Data`、`Key`、`CheckedAt`），其他狀態為 nil。`Reason` 同時是 `Task.StatusReason`。
- **篩選。** `HoldFilter.Field`／`Value` 比對 `Data` 中任何一層同名欄位的值，或該欄位陣列中的元素；數字以文字比較。`HoldFilter.Reason` 比對完整的原因。
- **事件。** 建立時寫入 `status`（`to: held`）與 `hold`（原因與資料），內容改變時再寫一筆 `hold`。`hold` 已加入 `fleet.LifecycleEvents`。
- **同一來源只有一筆。** issue 任務以「專案＋issue 編號」識別；手動任務以 `Hold.Key` 識別，沒有 key 就不去重。只要來源已有未結束的任務（不限 `held`，issue 的一般派工與 scout 也算），就原樣回傳那一筆，所以呼叫端要看回傳任務的 `Status`。反過來，issue 有保留中的任務時，`IssueTracker.Dispatch` 會回傳 `ErrIssueBusy`。`Store.CreateTask` 一如以往不檢查來源。
- **解除只會成功一次。** 其餘呼叫者得到 `ErrNotHeld`，取消之後才解除也是。如果同一來源有另一筆未結束的任務（例如重試了先前失敗的任務），回傳 `ErrSourceBusy`，任務維持保留，可稍後再試。
- **解除後照一般規則排程。** 並行、預算、分支與 `Project.Serial` 全部適用。同優先度以建立時間排序，等待期間不會失去順位。
- **繞不過去。** `Store.Transition` 不接受 `held → queued`，`Retry`、`Reply`、`Pass` 對保留中的任務都會被拒絕。
- **取消。** `Commander.Cancel` 與 `Discard` 照常可用，取消後不可再解除。

重新讀取 issue 時，請在 `Events` 帶上 `fleet.EventIssueLinked`，payload 為 `{"number": 312, "title": "...", "items": [{"id": "item-5", "text": "..."}]}`。`IssueTracker` 依最後一筆決定完成後勾選哪些項目；沒有這筆事件就不會勾選。

## 其他元件對保留中任務的行為

| 元件 | 行為 |
|---|---|
| `Scheduler` | 不啟動、不計入並行名額、不擋住其他任務（包含 `Serial` 專案） |
| `Runner.Recover` | 不視為中斷，也不回報缺少 worktree；重啟後內容不變 |
| `Watcher`（閒置提醒） | 不檢查存活、不產生 wake；解除與取消也不產生 wake |
| `Reconciler` | 不處理。issue 在等待期間關閉時，由嵌入方決定是否取消 |
| `Commander.Digest` | 計入 `DigestCounts.Held`，不計入 `Queued`，也不算等待擁有者 |
| `Reclaimer` | 視為未結束的任務，不回收；若路徑上真的有目錄，指名該任務時回報 `the task is held` |

## 降版

舊版執行檔不認得 `held`，不會執行這些任務，但也無法取消它們；digest 不會計入，同一 issue 也可能被重複派工。資料不會損壞，再升級後會恢復。建議降版前先取消或解除保留中的任務。

## alice 由 `waiting_dependency` 遷移

| 現行繞法 | 改用 |
|---|---|
| 直接 INSERT `fleet_tasks`（`dependencyWaits.create`） | `Commander.Hold`，blockers 等放進 `Hold.Data` |
| `dependencyWaits.update` 與 `checked_at` | `Store.UpdateHold` 與 `Task.Hold.CheckedAt` |
| `dependencyWaits.release` | `Commander.Release` |
| 自行處理的 `Cancel` 與 `Digest` 加總 | `Commander.Cancel`、`DigestCounts.Held` |
| `waitingTask`、`idx_fleet_tasks_waiting_issue` | `created == false` 時的回傳值 |
| `dependency.waiting`、`dependency.ready` 事件 | `hold` 事件與 `held → queued` 的 `status` 事件 |
| `fleetWireStatus` | 可保留：API 若仍要回報 `queued` 加旗標，改為對應 `StatusHeld` |

`fleet_acceptance_log` 是 alice 自己的資料表，不在 `Release` 的交易內。請把驗收條件放進 `Release.Events` 的一筆 alice 自訂事件（與解除一起提交），再由它補寫該表。不要在解除成功後才第一次保存，因為排程器可能已經啟動任務。

### 既有的資料列

升級後，`waiting_dependency` 的資料列仍不會被執行，且仍算是該 issue 未結束的任務，但 `Commander.Cancel` 與 `Release` 都無法處理它們。資料庫裡若有這種資料列，請在 alice 啟動時、`Scheduler.Run` 與 HTTP 服務開始之前轉換一次：

```go
const old fleet.Status = "waiting_dependency"
tasks, err := store.ListTasks(ctx, fleet.TaskFilter{Statuses: []fleet.Status{old}})
// err 處理省略
for _, t := range tasks {
    // alice 自行實作：由 fleet_dependency_waits 組出原因與資料。
    // 讀不到時給一個原因即可，下次檢查會更新。
    reason, data := holdFromDependencyWait(t.ID)
    if _, err := store.AdoptHeldTask(ctx, t.ID, old, fleet.Hold{Reason: reason, Data: data}); err != nil {
        return err
    }
}
```

`AdoptHeldTask` 保留任務 ID、內容與歷史，只接受 alice-core 不認得的狀態，並以目前狀態為條件，所以中斷後可以整段重跑（重跑時只會列出還沒轉換的）。全部轉換完成後：

1. 確認 `waiting_dependency` 的資料列為零，再執行 `DROP INDEX IF EXISTS idx_fleet_tasks_waiting_issue`。這是 alice 自建的索引，alice-core 不會移除它。
2. 確認不再需要後，移除 `fleet_dependency_waits`。

舊事件裡的 `waiting_dependency` 與 `dependency.*` 不會改寫（事件表只能附加），顯示歷史的程式仍要能處理這些值。轉換後若要退回仍使用繞法的 alice，先取消或解除保留中的任務，因為舊版不認得 `held`。
