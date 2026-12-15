# 会計コアの受入テスト

[PostgreSQL のテスト](../internal/accounting/acceptance_test.go) と [Temporal の障害試験](../scripts/test-temporal.sh) で現行の保証範囲を確認する。[認識ポリシーの目標仕様](adr/0004-recognition-policy.md) に対して不足している条件は別途検証する。

| ケース | テストと合格条件 | 残る条件 |
|---|---|---|
| 同じイベントを100回送信 | Retry100。2接続で交互に同じ結果を受け取り、入力・仕訳・売掛明細は各1件、残高は10,000円 | 1入力から意図的に複数仕訳を作る場合、比較単位は仕訳集合 |
| 同じ認識対象を並行処理 | ConcurrentRecognition。異なる発行元とIDで同時開始し、片方だけ成功。もう片方は認識キーの一意制約違反で入力もロールバック | 異なる対象キー間の重複は検出しない |
| DB確定直後のWorker停止 | test-temporal.sh。承認結果のコミット後、Activity応答前に[試験専用Worker](../cmd/worker/crash_test.go)が終了。通常Workerで同じRunを完了し、締め・判断・スナップショット各1件、元の仕訳2件 | 対象は月次締め。仕訳登録は同期処理 |
| 翌月に同じ集計を再送 | StableScopeSubject。12月分を別IDで1月に送っても未払金は100万円のまま | 上流が同じ subject を提供する前提。範囲の自動生成、部分重複、保留は未対応 |
| YAML変更 | YAMLChange。新版の科目を新規計上に適用し、過去の入力は旧版で同じ仕訳を再現 | 旧評価器自体の再現は対象外 |
| 決済結果が先着 | CaptureBeforeSale。消込元がなければ登録せず、逆順バッチの再送後に12月売掛金、1月PSP未収が各10,000円 | 別リクエスト間の永続待機は未対応 |
| 承認待ち中の追加計上 | PostingDuringReview。変更前の申請は STALE、スナップショット0件。再申請後に新規明細を含めて確定 | 未受信イベントは上流照合が必要 |
| 訂正・取消・再認識 | AppendOnlyHistory。10万→8万→0→8万円。各操作を再送し、4件の履歴と初回キーを保持 | 差額・対象IDは入力側が指定。原認識の強制参照、過剰取消防止、再認識の承認は未対応 |

## [月次締めの回帰試験](../internal/accounting/integrity_test.go)

- TestPeriodBoundary は1月締め後に12月分100万円を再送し、保留1件、確定残高と再計算残高の一致、直接SQLによる遡及登録の拒否を確認する。
- TestPeriodOrderDuringReview は初回審査中の過去月登録で申請が STALE になり、直接SQLでも先に1月を締められないことを確認する。
- TestJournalPlan は貸借の一致した欠落、余分な仕訳、同件数の金額差、審査中の欠落、旧データの検証を扱う。

## 実行方法

リポジトリのルートで実行する。Goテストは一時スキーマを作成できる検証用PostgreSQLを使う。接続先未指定時はDBテストがスキップされる。

```sh
export OPENSUBLEDGER_TEST_URL='postgres://postgres:test@localhost:5432/postgres?sslmode=disable'
go test -race -count=1 -v -run '^TestAcceptance' ./internal/accounting
docker compose build app
sh scripts/test-temporal.sh
```

障害試験は独立したComposeプロジェクトにサンプルデータを作成し、終了時に専用コンテナとボリュームを削除する。通常のアプリイメージには異常終了用のバイナリを含めない。
