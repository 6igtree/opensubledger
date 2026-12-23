# 会計コアの受入テスト

[PostgreSQL のテスト](../internal/accounting/acceptance_test.go) と [Temporal の障害試験](../scripts/test-temporal.sh) で現行の保証範囲を確認する。[認識ポリシー](adr/0004-recognition-policy.md) のうち Phase 2 以降の条件は「残る条件」に記す。

| ケース | テストと合格条件 | 残る条件 |
|---|---|---|
| 8つのユースケース | Scenarios。配送、月次還元金、マーケットプレイス、決済失敗、部分入金、減額訂正、締め後の遅着、外部計算済み税額を同じ契約・評価器・帳簿で処理し、残高と保留を確認 | 訂正の上限と承認は Phase 2 |
| 同じイベントを100回送信 | Retry100。2接続で交互に同じ結果を受け取り、判断・仕訳は各1件、残高は10,000円 | — |
| 同じ認識対象を並行処理 | ConcurrentRecognition。異なる発行元とIDで同時開始し、片方が完了、もう片方は COVERAGE_CONFLICT で保留 | — |
| 部分重複 | PartialOverlap。1〜5の認識後、4〜8は全体を保留し、6〜8を消費しない。後から6〜8は認識できる | 保留の解決は Phase 2 |
| 範囲の再送 | ScopeCoverage。12月分を別IDで1月に送っても保留し、未払金は100万円のまま。部分月・軸の欠落・方式違いは拒否 | — |
| YAML変更 | YAMLChange。新版の科目を新規計上に適用し、過去の判断は旧版で同じ結果を再現。認識方式の変更は拒否 | 旧評価器の実行は対象外（版の不一致を報告） |
| 決済結果が先着 | CaptureBeforeSale。消込元が届くまで待機し、到着後に12月売掛金、1月PSP未収が各10,000円 | — |
| 承認待ち中の追加計上 | PostingDuringReview。変更前の申請は STALE、スナップショット0件。再申請後に新規明細を含めて確定 | 未受信イベントは上流照合が必要 |
| 訂正・取消・再認識 | AppendOnlyHistory。10万→8万→0→8万円。各操作は原イベントを参照する新しい認識。再送で履歴は不変、初回キーの再利用は保留 | 独立した仕訳の追記例。系列操作の検証は下記を参照 |
| DB確定直後のWorker停止 | test-temporal.sh。osl_app から承認関数の実行と締めの直接登録が拒否されること、承認の再実行で記録が増えないことを確認。確定のコミット後、Activity応答前に[試験専用Worker](../cmd/worker/crash_test.go)が終了。通常Workerで同じRunを完了し、締め・承認・結果・スナップショット各1件、元の仕訳2件 | 対象は月次締め。仕訳登録は同期処理 |

## [整合性の回帰試験](../internal/accounting/integrity_test.go)

- TestPeriodBoundary は1月締め後に12月分を再送して保留を確認し、確定残高と再計算残高の一致、直接SQLによる遡及登録とスナップショットなしの締めの拒否を確認する。
- TestPeriodOrderDuringReview は初回審査中の過去月登録で申請が STALE になり、先に1月を締められないことを確認する。
- TestCommitChecks は直接SQLで、明細の追加、同じ目的の余分な認識、仕訳のない判断、仕訳不要の判断への仕訳、有効でない方針版、残額を超える配賦をコミットできないことを確認する。
- TestCloseDetectsBypassedTriggers はスーパーユーザーがトリガーを止めて明細を足した場合に、締めの再照合で検出することを確認する。
- [締めの統制の試験](../internal/accounting/close_control_test.go)は、osl_app から締め・スナップショット・レビュー・承認・結果への直接登録、会計表の UPDATE・DELETE・TRUNCATE、トリガーの無効化、スキーマへのオブジェクト作成、`session_replication_role` の変更、承認関数の実行が拒否され、osl_approver からは会計表への登録と準備・確定ができないこと、すべての関数の search_path が固定されていることを確認する。承認がなければダイジェストを知っていても確定できず、レビューと異なるダイジェストは承認できないこと、承認後の仕訳の追加・失敗案件の試行の入れ替わり（件数は同じ）・方針の版の追加で STALE になること、確定の再呼び出しで締め・スナップショット・結果が各1件のままで、スナップショットがビューの残高・未消込明細と一致すること、判断のないRunは再申請で EXPIRED になり承認できず、承認済みで未確定のRunは再申請時に確定することを確認する。
- [分離レベルの試験](../internal/accounting/isolation_test.go)は、REPEATABLE READ のトランザクションで承認後に追加された仕訳を見落として締めを確定できた現象を再現し、REPEATABLE READ・SERIALIZABLE のトランザクションでの直接の締めの確定と処理記録の登録が拒否されること、READ COMMITTED での確定は STALE になることを確認する。接続の既定の分離レベルを REPEATABLE READ・SERIALIZABLE にしても、Go の API による受付・方針の登録・再試行・締めの準備・承認・確定は成功することも確認する。また、直接SQLによる方針の登録でも、版番号・適用開始日が進まないもの、判断済みの会計日や締め済みの月に適用するもの、定義と列が一致しないものが拒否されることを確認する。
- [締めWorkflowの試験](../internal/closing/closing_test.go)は、シグナルが届かなくてもタイマーで承認を見つけて確定し、STALE では確定せずに終わることを確認する。
- [認識目的の試験](../internal/accounting/purpose_test.go)は、使用済みの目的の削除・方式変更・廃止後の復活・廃止した目的へのルールを拒否し、表示名の変更を許すこと、目的の改名にあたる新しい目的や、ルールのなかった目的へのルールの追加は、重複を名指しで確認するまで登録できず確認内容が記録されること、DB が廃止済みの目的での認識を拒否することを確認する。
- [帳簿ごとの処理の試験](../internal/accounting/processing_test.go)は、同じイベントで一方の帳簿が FAILED、他方が COMPLETED になり、方針の修正と再試行（版の明示、操作IDの冪等性）で失敗した帳簿だけが確定すること、確定済みの判断の再試行・操作IDの使い回し・直接SQLでの試行の追記を拒否すること、コミット時の検査に違反した帳簿だけが失敗することを確認する。
- [イベントの試験](../internal/accounting/event_test.go)は全サンプルの適合、帳簿の混入や金額の精度超過などの拒否、契約とコアの間で項目が落ちないことを確認する。形式の規則は[契約の試験](../internal/contract/contract_test.go)で確認する。
- [イベントの種類の試験](../internal/accounting/event_types_test.go)は、同時の変更、互換性のない変更の一括拒否、改訂の追記、種類に合わない方針の拒否を確認する。照合の規則は[契約側の試験](../internal/contract/event_type_test.go)で確認する。

## [受信キーの衝突](../internal/accounting/quarantine_test.go)

- TestQuarantine は同時再送と、衝突を含む入力を検証する。原本の保持、他のイベントの登録、承認後の衝突による STALE、未解決時の再申請拒否、承認者限定の冪等な却下を確認する。
- TestQuarantineScopeAndHistory は東京・UTCで月が異なる通知、複数の変更内容、JSONの空白違い、全件却下後も古い承認を再利用できないことを検証する。

## [イベントの同一性](../internal/accounting/event_identity_test.go)

- TestEventIdentity は、空の項目の有無、日時のオフセット、金額の末尾のゼロだけが異なる再送が保存済みの結果を返し、隔離しないことを確認する。
- TestEventColumnsFromPayload は、直接SQLで登録しても種別・発生日時・取引IDを内容から、ハッシュを原文から DB が導くこと、内容と行のキーの不一致・6桁を超える小数秒・ハッシュの指定を拒否することを確認する。別の内容のダイジェストを指定した隔離行は自身の内容のダイジェストで保存され、それを却下しても、その別の内容の再送は未解決のまま締めを止める。
- TestEventInstantAtMonthEnd は、7桁の小数秒を拒否し、東京の 12月31日 23:59:59.999999 が DB でも12月に残ること、帳簿が発生日より前の会計日を記録した場合はその月から締めを止めることを確認する。

## [認識系列](../internal/accounting/series_test.go)

100,000円から20,000円の減額を2接続で計100回送信し、80,000円の全額取消後もRegistryは1件。別々の60,000円減額を競合させた場合は一方が保留、残額は40,000円となる。直接DBに残額と異なる取消や、入力と異なる金額の貸借一致した明細を書き込んでも確定できないことを検査する。TestSeriesOriginUnique は、計画・仕訳・対象キーをそろえても、同じイベント・目的の2件目の認識を書き込めないことを確認する。

[再認識の検証](../internal/accounting/reinstatement_test.go) では、全額取消前・証憑不足・承認前・異なるダイジェスト・権限不足を拒否する。空の配列・オブジェクトを加えた再申請は同じ申請を返す。2接続の並行計上で80,000円の認識は1件だけ増える。未決申請と承認後の未計上は締めを止める。競合した承認は再度の取消後にも復活せず、適用方針版の変更でも古い承認が失効する。TestReinstatementWithdrawal は、承認後の申請を承認者だけが理由とダイジェストを付けて取り下げられ（同じ取り下げの再実行は同じ結果）、取り下げた申請は計上できず締めを止めないこと、未承認の申請は取り下げられず、訂正は新しい操作IDで申請することを確認する。TestReinstatementSeriesOrder は、直接SQLで系列の既存の記録より小さいIDを指定した再認識・取消を拒否し、前の周期の承認を復活させられないことを確認する。

## 依存待ち

[DB試験](../internal/accounting/dependencies_test.go)で、逆順の入金・決済・売上、訂正と取消、同一試行の同時実行、コミット後の再実行、期限切れ・適用版変更、待機中の締め停止を検証する。[Workflow試験](../internal/dependencies/workflow_test.go)では Activity 障害時の再試行と待機タイマーを検証する。

## 訂正と締めの回帰試験

- [繰延予定と締め前の照会](../internal/accounting/deferral_test.go)では、予定日の月末境界、入金済みの前受取引の認識、日付・金額・明細範囲の相違、承認者による却下、理由別の停止件数、承認後の変化、並行登録と締め確定の競合を検証する。
- [入金差額](../internal/accounting/settlement_test.go)では手数料控除、過入金の預り金計上、説明のない差額の保留・締め停止・却下後の再取込を検証する。原本の金額・配賦先や方針の金額項目と異なる期待仕訳は、貸借が一致してもDBで拒否する。
- [訂正と消込](../internal/accounting/adjustment_test.go)では追加債権への入金の先着、同時配賦の上限、元の債権と確定月の不変性、全額回収後の減額による返金債務と翌月の返金を検証する。
- [締め月と期限](../internal/accounting/period_test.go)では初回月の固定、開始前の保留、空の初月の締め、期限後の承認拒否、複数 Worker による期限切れ申請の復旧を検証する。

## Phase 2 差分の回帰試験

- [重複と消込](../internal/accounting/settlement_test.go)では金額表記だけが異なる別IDの却下と締め、同一IDの隔離、実額・配賦先・部分重複の拒否、方針と異なる科目・貸借・未消込区分の拒否を確認する。
- [過去イベント取込](../internal/accounting/backfill_test.go)では発生順とID順が逆の増額・減額・取消を複数接続と再開時に検証する。元帳簿と同じ85,000円の取消、同時刻の保留、直接SQLによる順序違反の拒否を確認する。TestLiveReversalDuringBackfill では、通常受付の取消を新帳簿だけで待機させ、手動再試行でも先行分を追い越せず、Worker 再開後に両帳簿で20,000円の減額と80,000円の取消が各1件となることを確認する。
- [繰延予定](../internal/accounting/deferral_test.go)では却下前の実績が保持され、却下後に別の予定で認識した実績が混入しないことを確認する。
- `sh scripts/test-licenses.sh` では依存一覧の取得失敗（出力なし・一部出力）とライセンスファイルの欠落で配布ビルドを開始しないことを確認する。

- [消し込まない帳簿](../internal/accounting/ignored_allocation_test.go)では年間契約の同じイベントを、前受金を取り崩す帳簿、仕訳不要の帳簿、消込なしで記帳する帳簿で12か月処理して締める。指定のない帳簿の失敗、依存待ち、直接SQLによる消込先の脱落の拒否も確認する。
- [登録中の再送と締め](../internal/accounting/submit_lock_test.go)では、確定前の登録がある間に同じイベントの再送や締めの準備が待つこと、確定後は保存済みの結果を返し、その仕訳を締めに含めること、取消後は再送側が計上することを確認する。

- [消込先の決定](../internal/accounting/settlement_target_test.go)では、同じ入金が帳簿の方針に応じて異なる債権を消し込むこと、候補が複数なら失敗すること、直接SQLで方針にない目的や候補の一方を選べないことを確認する。

## 実行方法

リポジトリのルートで実行する。Goテストは一時スキーマを作成できる検証用PostgreSQLを使う。接続先未指定時はDBテストがスキップされる。

```sh
export OPENSUBLEDGER_TEST_URL='postgres://postgres:test@localhost:5432/postgres?sslmode=disable'
go test -race -count=1 -v -run '^(TestAcceptance|TestScenarios)' ./internal/accounting
docker compose build app
sh scripts/test-temporal.sh
```

障害試験は独立したComposeプロジェクトにサンプルデータを作成し、終了時に専用コンテナとボリュームを削除する。通常のアプリイメージには異常終了用のバイナリを含めない。
