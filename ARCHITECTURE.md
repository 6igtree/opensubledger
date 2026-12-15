# 設計レビューと実装案

2026-12-15 / draft。以下は実装前の設計。動作する範囲は README を参照。

## 判断

小規模に着手する。導入先が既存の決済を維持でき、締め後の差分を具体的な金額で検証できる点が強い。一方、[Formance](https://docs.formance.com/v3.2/modules/reconciliation) も外部残高との照合と例外管理を提供する。台帳自作を決める前に、同じ返品事例で締め版、原伝票追跡、配賦の排他、運用負担を比較する。

## 責務と境界

決済要求、再試行、取消・返金の実行は外部決済基盤（構想中の OpenPayment 等）が担当する。売上の認識は業務事実と会計方針で決める。決済失敗や再試行終了を貸倒確定とみなさない。貸倒や返金債務の認識は別の根拠を必要とする。業務イベントは決済基盤を経由せず直接取り込める。

自社サービスは注文・履行、PSPは決済結果、銀行は実入出金、ERPは総勘定元帳の正となる。OpenSubledger は認識根拠、精算、配賦、補助元帳、会計締め、転記履歴を所有する。請求締めと精算締めは会計締めから独立させる。

Go のモジュラーモノリスと PostgreSQL を想定。API と Worker は別プロセス。Connect RPC と React は業務フロー確定後に追加する。Temporal は外部処理・承認待ち・再試行を担当し、IDを受け渡す。業務状態はDBに残す。

```mermaid
erDiagram
  SOURCE_EVENT }o--o{ ACCOUNTING_FACT : supports
  ACCOUNTING_FACT ||--o{ JOURNAL_ENTRY : generates
  JOURNAL_ENTRY ||--|{ POSTING : contains
  POSTING ||--o| OPEN_ITEM : creates
  OPEN_ITEM ||--o{ ALLOCATION : applies
  SETTLEMENT_LINE ||--o{ ALLOCATION : funds
  ACCOUNTING_PERIOD ||--o{ CLOSING_RUN : versions
  CLOSING_RUN ||--o{ SNAPSHOT_ITEM : freezes
  JOURNAL_ENTRY ||--o{ SNAPSHOT_ITEM : included
  SNAPSHOT_ITEM }o--o{ EXPORT_ITEM : mapped
```

## 実装前に解消するリスク

1. **通知と計上の重複**。受信契約は entity_id、source、event_id、type、schema_version、object_id、occurred_at、payload。受信側で received_at と正規化した内容のハッシュを付ける。同一法人・送信元・IDで内容が異なれば隔離。取引認識と決済確定の両方が必要な例では、先着を保留し、両方そろった時点で一つの計上事実を確定する。仕訳は法人・帳簿・業務事実ID・仕訳目的で一意にする。ルール版を変えても重複を許さない。
2. **締めと書込みの競合**。仕訳登録は同一トランザクションで対象期間行を FOR SHARE で取得し OPEN を確認、一意キー・仕訳・明細・Outbox をまとめて確定する。締め側は同じ行を FOR UPDATE で取得し CLOSING に遷移。新規登録を止めてから対象を固定する。受付済み未処理があれば承認を止め、対象固定を破棄して再開するか、理由付きで保留する。未着データは送信元の締切・件数・総額と突合する。VALIDATING → REVIEWING → CLOSED と進め、遅着を黙って翌月扱いにしない。
3. **返金と資金決済の混同**。返品の認識、PSP返金成功、返金原資の控除、事業者からの回収を別々に記録。決済→PSP精算行→実入金、取引→事業者精算行→振込結果を部分配賦でつなぐ。残高行を一定順でロックし予約を含めて検査する。不明差額は保留する。
4. **外部結果不明**。振込・返金・転記は操作キーと送信内容を先に保存。成否不明なら UNKNOWN として再送を止め、照会か人手で結果を確認する。CSV発行は転記成功を意味しない。再締め時には旧版の転記済み明細との差分を承認する。
5. **早期の複雑化**。月1,000万件の平均は約3.86件/秒だが締め時の読取負荷は別。まず非分割でピーク、締め時間、WAL、索引容量を測定する。[PostgreSQLの分割制約](https://www.postgresql.org/docs/current/ddl-partitioning.html) を踏まえ、分割時は全期間の一意キーを非分割表に残す。ルールは固定のGo関数から始め、評価時の入力と版を保存する。
