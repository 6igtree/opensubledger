# OpenSubledger のアーキテクチャ

[最上位の設計思想と7原則](VISION.md) · [用語](DOMAIN.md) · [会計イベントの設計判断](docs/adr/0003-accounting-events.md)

## 共通コアの実装確認

2026-12-16、コード e5de137 を対象に確認。独立した配送デモの機能は含めない。

| 原則 | 現在の根拠 | 制約・残課題 |
|---|---|---|
| ① 業種非依存 | [ルール評価](internal/accounting/rules.go)は属性と金額を参照し、[異業種の例](internal/accounting/rules_test.go)を同じ経路で処理する | 配送専用処理は別の試作。正式画面への統合は未完了 |
| ② 会計イベント駆動 | [登録処理](internal/accounting/store.go)は1入力に対して仕訳不要または複数仕訳を保存する | 独立した会計イベント、多対多の根拠、個別と集計の重複排除は未実装。JSONLの一括取込は個々の入力を処理する |
| ③ 責務分離 | [入力と計上](internal/accounting/rules.go)は上流が算出した金額を使う | 税計算結果の来歴やERP転記結果との照合は今後の対象 |
| ④ 発生主義 | [後払い・前払いテスト](internal/accounting/batch_test.go)で決済失敗後の債権維持と前受金振替を検証 | 認識日は入力の会計日と方針に依存。適切な方針の選択は導入側が担う |
| ⑤ 整合性 | [DB制約](internal/accounting/schema.sql)で貸借一致、キーの一意性、更新・削除拒否、消込上限、期間ロックを検査 | JPYのみ。異なる識別子で届く同一事象には共通の認識キーが必要 |
| ⑥ 監査可能性 | [再評価](internal/accounting/store.go)と[追跡](internal/accounting/batch.go)で入力・ルール版・仕訳不要の理由を確認可能 | 正規化済み入力を保存。原証憑、旧評価器、汎用訂正履歴、ERPまでの追跡は未完了 |
| ⑦ 継続実行 | [月次締め](internal/closing/closing.go)はTemporalで承認を待ち、[判断と締め結果](internal/accounting/close.go)をPostgreSQLに保存 | 取込・仕訳はDBトランザクション。別取込をまたぐ到着待ちと再開は未実装 |

## 目標構成

[認識ポリシーと訂正の設計](docs/adr/0004-recognition-policy.md) に従い、事実・判断・認識・記帳を区別する。

Goのモジュラーモノリス内の論理境界を示す。配置単位やリポジトリの分割は要求しない。

| 領域 | 所有する責務 |
|---|---|
| Public Interface | [Accounting Event Schema v1](DOMAIN.md)、取込、将来のAPI・SDK。業務データからの変換は任意のアダプターに置く |
| Accounting Core | [方針](docs/accounting-policies.md)、判断、認識、Registry、Money、仕訳、期間、監査証跡。未消込・配賦を使う場合の上限と、照合に必要な事実・整合性検査もここで管理する |
| Financial Operations | 締めの進行、[網羅性の照合と例外解決](docs/audit.md)、[仕訳集約と出力](docs/integrations.md)。コアの確定処理を通す |
| Optional Extensions | Rule Pack、[独自検証](docs/extensions.md)、税コード変換、[請求・帳票](docs/documents.md)、[経理画面](docs/accountant.md)、ERP Connector。未導入でも業務事実から記帳できる |
| Infrastructure | PostgreSQLに業務記録を保持し、Temporalで待機・再試行を制御する |

### 責務と境界

決済要求、再試行、取消・返金の実行は外部決済基盤（構想中の OpenPayment 等）が担当する。売上の認識は業務事実と会計方針で決める。決済失敗や再試行終了を貸倒確定とみなさない。貸倒や返金債務の認識は別の根拠を必要とする。業務イベントは決済基盤を経由せず直接取り込める。

自社サービスは注文・履行、PSPは決済結果、銀行は実入出金、ERPは総勘定元帳の正となる。OpenSubledger は認識根拠、精算、配賦、補助元帳、会計締め、転記履歴を所有する。請求締めと精算締めは会計締めから独立させる。

### 実行経路

現行はCLIと締めWorker。APIとWorkerの分離、Connect RPCとReactは計画段階。単純な記帳は同期トランザクションで完結できる。依存イベント待ち、承認、外部検証、大量取込の進行、繰延、締め、ERP連携と障害復旧は必要に応じてTemporalで制御する。イベントごとのWorkflowは必須にしない。履歴にはID、期間、結果を渡し、明細はDBからActivityが読み取る。同期・非同期とも同じコアで確定する。

現行の[締めWorkflow](internal/closing/closing.go)は実行期限が7日で、期限切れ時にDBの申請が未決のまま残り得る。今後はRun IDでDBと実行状態を突合し、停止と期限切れを区別する。確定済み結果を優先し、未決の終了案件だけに失効履歴を追加する。再申請時は再照合し、旧Runへの承認を流用しない。

### 永続化（目標）

イベント識別情報、判断、認識、Registry・Coverage、仕訳・明細、未消込・配賦、期間、締めスナップショットの識別情報と対象、ERP出力対応はリレーショナルに管理する。入力ペイロード、拡張属性、ルールの定義スナップショット、外部応答・検証の詳細にはJSONBを使える。バイト単位の原本が必要なら正規化済みJSONと別に保持する。

現行は[仕訳1行のJSONB配列](internal/accounting/schema.sql)を検査する。正規化後は明細の追加も含めて確定後の変更を拒否する。認識キー確保、認識・仕訳ヘッダー・全明細、関連する未消込項目・配賦を同一トランザクションで確定する。行単位の制約に加え、確定時にDBで空仕訳、片側欠落、貸借不一致、期待仕訳との差を検査する。移行前後で明細順、残高、消込、確定CSVを突合する。


```mermaid
erDiagram
  TRANSACTION }o--o{ BUSINESS_EVENT : groups
  BUSINESS_EVENT }o--o{ ACCOUNTING_EVENT : supports
  AGGREGATE_INPUT }o--o{ ACCOUNTING_EVENT : supports
  ACCOUNTING_EVENT ||--o{ ACCOUNTING_DECISION : evaluated
  ACCOUNTING_BOOK ||--o{ ACCOUNTING_DECISION : governs
  ACCOUNTING_DECISION ||--o{ ACCOUNTING_RECOGNITION : confirms
  ACCOUNTING_RECOGNITION ||--|{ JOURNAL_ENTRY : generates
  JOURNAL_ENTRY ||--|{ POSTING : contains
  POSTING ||--o| OPEN_ITEM : creates
  OPEN_ITEM ||--o{ ALLOCATION : applies
  SETTLEMENT_LINE ||--o{ ALLOCATION : funds
  ACCOUNTING_PERIOD ||--o{ CLOSING_RUN : versions
  CLOSING_RUN ||--o{ SNAPSHOT_ITEM : freezes
  JOURNAL_ENTRY ||--o{ SNAPSHOT_ITEM : included
  SNAPSHOT_ITEM }o--o{ EXPORT_ITEM : mapped
```

## 残るリスクと設計方針

1. **通知と計上の重複**。[受信キー](DOMAIN.md)と[帳簿別の認識対象](docs/adr/0004-recognition-policy.md)を区別する。複数の入力が必要な場合、先着を保留し、根拠がそろってから判断する。
2. **締めと書込みの競合**。現行は帳簿行で直列化し、承認時に再照合する。将来、期間単位に分離する場合は仕訳登録時に対象期間行を FOR SHARE で取得し OPEN を確認、一意キー・仕訳・明細・Outbox をまとめて確定する。締め側は同じ行を FOR UPDATE で取得し CLOSING に遷移。新規登録を止めてから対象を固定する。受付済み未処理があれば承認を止め、対象固定を破棄して再開するか、理由付きで保留する。未着データは送信元の締切・件数・総額と突合する。VALIDATING → REVIEWING → CLOSED と進め、遅着を黙って翌月扱いにしない。
3. **返金と資金決済の混同**。返品の認識、PSP返金成功、返金原資の控除、事業者からの回収を別々に記録。決済→PSP精算行→実入金、取引→事業者精算行→振込結果を部分配賦でつなぐ。残高行を一定順でロックし予約を含めて検査する。不明差額は保留する。
4. **外部結果不明**。振込・返金の実行結果は外部から取り込む。ERP転記は操作キーと送信内容を先に保存。成否不明なら UNKNOWN として再送を止め、照会か人手で結果を確認する。CSV発行は転記成功を意味しない。再締め時には旧版の転記済み明細との差分を承認する。
5. **早期の複雑化**。月1,000万件の平均は約3.86件/秒だが締め時の読取負荷は別。まず非分割で受信・計上の処理量、ピーク時の遅延、ロック競合、集約・締め時間、債権債務・残高の照会時間、WAL増加量、索引容量、Workflow起動数・履歴容量を測定する。[PostgreSQLの分割制約](https://www.postgresql.org/docs/current/ddl-partitioning.html) を踏まえ、分割時は全期間の一意キーを非分割表に残す。ルールは版管理されたYAMLで定義し、Goで評価する。

## 初期の比較検討（2026-12-15）

小規模に着手する。導入先が既存の決済を維持でき、締め後の差分を具体的な金額で検証できる点が強い。一方、[Formance](https://docs.formance.com/v3.2/modules/reconciliation) も外部残高との照合と例外管理を提供する。台帳自作を決める前に、同じ返品事例で締め版、原伝票追跡、配賦の排他、運用負担を比較する。

## 会計上の整合性

[4つの検証軸](VISION.md)のうち、現行の会計コアはイベント登録と同じトランザクションで期待仕訳を固定する。月次締めは帳簿をロックして期間順序と当月の仕訳集合を準備時・承認時に検証する。将来は期待仕訳を帳簿別の Accounting Decision に関連付け、認識ID単位で照合する。[上流照合](docs/audit.md)と[ERP向けの仕訳集約](docs/integrations.md)は別工程として計画している。
