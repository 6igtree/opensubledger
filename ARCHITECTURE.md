# OpenSubledger のアーキテクチャ

[最上位の設計思想と7原則](VISION.md) · [用語](DOMAIN.md) · [会計イベントの設計判断](docs/adr/0003-accounting-events.md)

## 共通コアの実装確認

2026-12-22、旧 Phase 2 完了時点のコードを対象に確認。独立した配送デモの機能は含めない。

| 原則 | 現在の根拠 | 制約・残課題 |
|---|---|---|
| ① 業種非依存 | [評価器](internal/accounting/evaluate.go)は属性・金額・役割を参照するだけで、[8つのユースケース](internal/accounting/scenario_test.go)を同じ経路で処理する | 配送専用処理は別の試作で、共通コアへの統合は未完了 |
| ② 会計イベント駆動 | [公開スキーマ](spec/accounting-event.v1.schema.json)の1入力から帳簿ごとに判断し、0件以上の認識を作る。集計は scope、個別は item で Registry に登録する | 全額取消後は承認を経て同じ系列に追記する。消込先や訂正・取消の原イベントが未着なら帳簿ごとに待機し、Temporal で再処理する |
| ③ 責務分離 | 金額・税額は上流の計算結果を受け取り、[税内訳](DOMAIN.md)は参照と形式のみ検証する | ERP転記結果との照合は未実装 |
| ④ 発生主義 | [決済失敗・前払いのテスト](internal/accounting/batch_test.go)で債権の維持と前受金の振替を検証 | 認識時点の方針選択は導入側が担う |
| ⑤ 整合性 | [DB制約とトリガー](internal/accounting/schema.sql)で貸借一致、Registry の一意性、期待仕訳との一致、追記のみ、期間ロック、消込上限、法人・帳簿の参照整合をコミット時まで検査 | CLI と Worker は所有者と分けた `osl_app`、承認は `osl_approver` で接続する。表の所有者とスーパーユーザーは検査を迂回できるため、締め時にも再照合する |
| ⑥ 監査可能性 | [再評価](internal/accounting/store.go)で方針版・評価器版が同じなら同じ判断を再現する。原本バイト列とハッシュ、参照関係、保留理由を保存 | 旧評価器の実行は不可（版の不一致として報告）。汎用訂正履歴、ERPまでの追跡は未完了 |
| ⑦ 継続実行 | [月次締め](internal/closing/closing.go)はTemporalで承認を待ち、[判断と締め結果](internal/accounting/close.go)をPostgreSQLに保存 | 取込・仕訳は同期のDBトランザクション |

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

現行はCLIと締めWorker。どちらも [internal/accounting](internal/accounting/store.go) のアプリケーション関数（Submit、Lookup、Trace、Held、Replay、MonthEnd、締めの Prepare・Decide・Confirm 等）を呼ぶ。関数は `*pgx.Conn` と接続プールの両方を受け付け、1呼び出しを1トランザクションで完結する。例外は SubmitTx で、組み込む側のトランザクションの中で[仕訳まで書く](docs/adr/0009-caller-transaction.md)。組み込む側には[公開 Go パッケージ](docs/adr/0010-public-package.md)を提供し、今後は[自社環境に置く API サーバー](ROADMAP.md)を加える。どちらも同じ関数を公開するだけの層とし、会計判断を持たない。経理画面は各社の管理画面に組み込む想定で、サンプルだけを提供する。単純な記帳は同期トランザクションで完結できる。依存イベント待ち、承認、外部検証、大量取込の進行、繰延、締め、ERP連携と障害復旧は必要に応じてTemporalで制御する。イベントごとのWorkflowは必須にしない。履歴にはID、期間、結果を渡し、明細はDBからActivityが読み取る。同期・非同期とも同じコアで確定する。

[締めWorkflow](internal/closing/closing.go)は実行期限が7日で、承認をシグナルか15分ごとのタイマーで確かめる。承認・確定の正本はDBの記録で、締めの準備・承認・確定は [ADR 0007](docs/adr/0007-database-privileges.md) のDB関数だけが書く。期限切れで残ったRunは同じ月の再申請時に、承認済みなら確定（変化があれば STALE）、判断がなければ EXPIRED として記録し、旧Runへの承認を新しいRunに流用しない。

### 永続化

イベント識別情報、処理状態、判断、認識、Registry、仕訳・明細・配賦、締めとスナップショットはリレーショナルに管理する。入力の正規化済み内容、拡張属性、方針の定義スナップショット、期待仕訳はJSONBに置き、入力は受信したバイト列とハッシュも保存する。正式リリース前は移行も旧スキーマとの互換性検査も作らず、スキーマを変えたら開発用DBを作り直す。

判断、認識、Registry、仕訳ヘッダー、全明細、配賦は同じトランザクションでのみ作成できる（判断の作成トランザクションIDで検査）。コミット時に空仕訳、片側欠落、貸借不一致、認識額との差、配賦の不足、期待仕訳との差を検査する。全表で UPDATE・DELETE・TRUNCATE を拒否する。

### DB レベルの整合性と権限

会計上の不変条件は、Goのドメイン検証（入力と方針）、DBの制約・トリガー（直接SQLを含む全書込み）、トランザクションと法人単位のロック（同時実行）、締め時の再照合（多重防御）の組み合わせで守る。

| 不変条件 | 主な防御 |
|---|---|
| 貸借一致・期待仕訳との一致 | コミット時の制約トリガー。締め時に再照合 |
| 認識の重複防止 | Registry の一意制約。事前照会で衝突を保留に回し、一意制約を最終判定とする |
| 確定記録の不変性 | 全表の更新・削除・TRUNCATE 拒否。確定済みの仕訳への明細・配賦の追加拒否 |
| 期間ロック | 処理状態の作成時に最新の締め月以前を拒否。締めは連続月のみ |
| 消込上限 | 配賦の作成時に法人ロックの下で残額を検査 |
| 法人・帳簿の分離 | 複合外部キー（認識・Registry・仕訳・明細が同じ法人・帳簿を参照） |
| 締めとスナップショット | 締めと同じトランザクションでのスナップショット作成を必須にする |

トリガーは表の所有者やスーパーユーザーなら無効化できる。そのため所有者とアプリケーション用のロールを分け、締めとスナップショットは照合を行う DB 関数からだけ確定する（[0007](docs/adr/0007-database-privileges.md)）。

```mermaid
erDiagram
  TRANSACTION }o--o{ BUSINESS_EVENT : groups
  BUSINESS_EVENT }o--o{ ACCOUNTING_EVENT : supports
  ACCOUNTING_EVENT ||--o{ EVENT_PROCESSING : "status per book"
  EVENT_PROCESSING ||--o| ACCOUNTING_DECISION : completes
  ACCOUNTING_BOOK ||--o{ ACCOUNTING_DECISION : governs
  ACCOUNTING_DECISION ||--o{ ACCOUNTING_RECOGNITION : confirms
  ACCOUNTING_RECOGNITION ||--|{ JOURNAL_ENTRY : generates
  ACCOUNTING_RECOGNITION ||--|{ RECOGNITION_COVERAGE : claims
  JOURNAL_ENTRY ||--|{ JOURNAL_LINE : contains
  JOURNAL_LINE ||--o{ ALLOCATION : "settles (open item)"
  JOURNAL_LINE ||--o{ ALLOCATION : "funds (settle line)"
  ACCOUNTING_PERIOD ||--o{ CLOSING_RUN : versions
  CLOSING_RUN ||--o{ SNAPSHOT_ITEM : freezes
  JOURNAL_LINE }o--o{ SNAPSHOT_ITEM : included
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

[4つの検証軸](VISION.md)のうち、現行の会計コアは帳簿別の Accounting Decision に期待仕訳を固定し、コミット時と月次締めの準備時・承認時に認識単位で照合する。[上流照合](docs/audit.md)と[ERP向けの仕訳集約](docs/integrations.md)は別工程として計画している。
