# 会計コアを試す

利用企業の科目・仕訳ルールは任意のディレクトリで管理します。[設定例](../examples/accounting/policy.yaml) は開発用です。コアは examples/ を自動で読み込みません。実行時は PostgreSQL に登録した定義を使います。

## Docker での検証

リポジトリのルートで実行します。次の例は demo 法人の primary 帳簿に対して動きます。最後の close は取り消せないため検証用DBで実行してください。

```sh
docker compose up -d --build
docker compose run --rm core init
docker compose run --rm core rules validate examples/accounting/policy.yaml
docker compose run --rm core preview examples/accounting/policy.yaml examples/accounting/marketplace.json
docker compose run --rm core rules apply examples/accounting/policy.yaml
docker compose run --rm core submit examples/accounting/delivery.json
docker compose run --rm core submit examples/accounting/marketplace.json
docker compose run --rm core submit examples/accounting/consulting.json
docker compose run --rm core close demo primary 2026-12
docker compose run --rm core show demo dispatch e1
docker compose run --rm core replay demo primary dispatch e1
```

配送は売上20,000円と費用15,000円の2認識、代理回収は借方10,000円と貸方9,000円・1,000円の複合仕訳、コンサルティングは検収売上75,000円の1認識になります。show は記録済みの入力と帳簿ごとの処理状態・判断・認識・仕訳を返します。replay は記録時の方針版で再評価し保存結果と比較します。評価器の版が異なる判断は再現できないと報告します。どちらも書き込みません。

自社の設定を使う場合、例えばホームディレクトリの accounting に policy.yaml と event.json を置き、読み取り専用でマウントします。設定ファイルをイメージに含める必要はありません。

```sh
docker compose run --rm -v "$HOME/accounting:/config:ro" core preview /config/policy.yaml /config/event.json
docker compose run --rm -v "$HOME/accounting:/config:ro" core rules apply /config/policy.yaml
docker compose run --rm -v "$HOME/accounting:/config:ro" core submit /config/event.json
```

Go 1.26 以上の環境では `docker compose run --rm core` の部分を `go run ./cmd/opensubledger` に置き換えられます。validate と preview は Go 単体で動きます。DBを直接使う処理は環境変数 OPENSUBLEDGER_DATABASE_URL に PostgreSQL 接続先を指定します。

## 月次締めと Temporal

CLIとWorkerは同じ版を使います。正式リリース前はDBの移行を提供しないため、スキーマが変わったら開発用DBを作り直してください（`docker compose down -v`）。締めの申請と判断には TEMPORAL_ADDRESS が必要です。

1. `close demo primary 2026-12` は受付後すぐに run_id を返します。同じ月の実行中の申請は同じRunに合流します。締め済みなら新しいレビューは作りません。確定状況は balances の closed で確認できます。
2. Worker は準備時と承認時に当月の貸借合計と、判断時に固定した期待仕訳を検証します。順序・ルールID・認識目的・対象キー・全明細（科目、借貸、金額、取引先、配賦等）を照合し、欠落・余分・内容差があれば確定しません。同じ検査はコミット時にもDBで行います。NO_POSTING_REQUIRED の期待仕訳は空です。当月の保留件数を `held_in_period`、処理失敗の件数を `failed_in_period` に表示します（締めは止めません。停止条件は ADR 0006 で Phase 2 に実装）。未消込残高は繰越可能です。
3. 返されたIDで `docker compose run --rm core review RUN_ID` を実行します。準備中は取得できません。判断件数は月末までの累計、金額は当月分です。journal と balances で明細を確認します。
4. `docker compose run --rm core approve RUN_ID reviewer1` で承認、または `docker compose run --rm core reject RUN_ID reviewer1` で差し戻します。承認者IDは自己申告です。最初の有効な判断を採用し、受付後は review で結果を確認します。
5. 承認時に帳簿をロックし、件数・金額・残高と仕訳CSVのハッシュを再確認します。CLOSED のときだけ期間ロック・スナップショットと判断を同時に保存します。STALE（変更あり）と REJECTED（差し戻し）は未確定で終了するので、内容を確認して再申請します。

PENDING はDBに判断がない状態です。Workflowの期限は7日です。期限切れや障害時にも PENDING が残る場合があるため、[Temporal UI](http://127.0.0.1:8233/) で実行状態を確認してください。実行終了後は新しいRunで再申請できます。

- UI のポートは OSL_TEMPORAL_UI_PORT で変更できます。Temporal の gRPC は Compose 内部だけで公開します。開発サーバーは認証なしのため本番利用不可です。
- `docker compose build app` の後に `scripts/test-temporal.sh` で、別の一時環境を使い、Worker 停止時の受付、Temporal 再起動、復旧後の件数を検証できます。

## 設定契約

- entity と book ごとに科目表、認識方式、ルール全体をまとめて版管理します。version は正整数、effectiveFrom は適用初日の YYYY-MM-DD です。timezone（IANA名）と currency は帳簿ごとに固定で、変更できません。同一版の同一設定は再登録可能です。変更には版と適用初日の両方を進めます。判断済み（COMPLETED）の日付や締め月に遡及する版は拒否します。FAILED や HELD は版の登録を妨げません。
- accounts は一意な code、表示名 name、種別 type（asset / liability / equity / revenue / expense）を持ちます。数字だけのコードは引用符で囲みます。
- recognition は認識目的ごとの重複防止方式です。purpose は会計上の不変の識別子、name は変更できる表示名です。一度使った purpose は後の版から削除できず、`status: retired` で廃止します。廃止した目的は復活できず、ルールの対象にもできません。新しい目的が、使用済みの目的（廃止済みを含む）と namespace とイベント種別を共有すると、同じ対象を二重に認識しうるため登録を止めます。内容を確認したうえで `rules apply POLICY.yaml --acknowledge 新しい目的` と指定すると登録でき、確認した重複は版と一緒に記録されます。`coverage: item` はイベントの `coverage.items`（発行元をまたいで共有する明細キー）を、`coverage: scope` は `dimensions` の全値と `source_period` の月を登録します。登録後に方式・名前空間・次元は変更できません。
- rules は id、event、purpose、任意の conditions、outcome、postings を持ちます。条件は attributes の文字列の完全一致です。同じ event と purpose に対する条件の重複は登録できません。`outcome: NO_POSTING_REQUIRED` は reason が必須で postings を持てません。
- postings の amount はイベントの amounts の名前、party はイベントの parties の役割です。計算式や任意コードは実行しません。金額は帳簿通貨の精度で正の値に限ります。
- 会計日は `occurred_at` を帳簿の timezone に変換した日付です。その日に有効な最も新しい版を選びます。法人内で、その版がイベント種別を扱う帳簿だけが判断します。扱う帳簿がなければ受付を拒否します。該当ルールなし・参照金額不足・貸借不一致・必要な対象範囲の欠落は登録しません。
- 受信キーは法人・source・id です。再送には保存済みの結果を返し、同じキーで内容が変わった場合は拒否します。

## 処理状態と保留

`submit` は帳簿ごとに `status` を返します。正常終了時も各帳簿の結果を確認してください。

| status | 意味 |
|---|---|
| COMPLETED | 判断済み。`decision.outcome` が RECOGNIZE（認識と仕訳あり）か NO_POSTING_REQUIRED（理由付きで仕訳なし） |
| HELD | 人の確認が必要。`hold.reason` が CLOSED_PERIOD（最新の締め月以前に発生）か COVERAGE_CONFLICT（同じ目的・対象キーが認識済み。`conflicts` に既存の認識元） |
| FAILED | その帳簿の方針・マスタ・DB の検査で判断を記録できなかった。`failure` に段階（evaluate・record）と理由、`policy_version` に試した版。他の帳簿の結果は確定する |

保留と失敗は判断を作らず、対象キーも消費しません。部分重複でもイベント全体を保留します。スキーマ違反など全帳簿に共通の誤りは受付全体を拒否し、何も保存しません。バッチ内で拒否が一つでもあれば、保留や失敗の記録も含めてロールバックします。`held ENTITY BOOK YYYY-MM` は帳簿の会計日で絞り、保留と失敗のイベント、受信日時、理由を返します。保留の承認・解決・訂正は Phase 2 です。

失敗の原因（方針・取引先マスタ・消込先の未着など）を直したら、`retry ENTITY BOOK SOURCE EVENT_ID OPERATION_ID [POLICY_VERSION]` でその帳簿だけを再処理します。

- 処理記録は試行番号付きで追記され、`show` の `earlier_attempts` に過去の試行が残ります。
- 操作の入力は OPERATION_ID・帳簿・イベント・POLICY_VERSION の組です。同じ入力の再実行は、その操作が作った試行を記録どおりに返します（`replayed: true`）。後から別の再試行で状態が進んでいても変わりません。最新の状態は `show` で確認します。
- 同じ OPERATION_ID で入力が違う要求は拒否します。拒否された要求は何も記録しないので、そのIDは未使用のままです。
- 再処理できるのは最新の試行が FAILED の帳簿だけです。確定済みの判断は変わりません。
- 会計日に有効な版が失敗時と異なる場合は、POLICY_VERSION にその版を指定しない限り拒否します。

初回は指定月より前に判断があると締められません。初回確定後は取引のない月も含め、翌月から順に締めます。

## 取引先マスタ

`core parties apply examples/open-items/parties.yaml` で法人内の全帳簿が共有する取引先を登録します。同一内容の再登録は可能です。役割と参照先は追加でき、ファイルから項目を消しても登録は残ります。名称の変更、コードの付け替え、同じ法人・接続先・役割でのコード重複はファイル全体を拒否します。先頭にゼロがあるコードは引用符で囲んでください。

[必須設定の例](../examples/open-items/strict.yaml)では、科目の counterparty.required が true のとき、仕訳行の party が指す役割に登録済みIDが必要です。role があればマスタ上のその役割も必要です。openItemManagement が true なら open または settle も必須です。プレビューは形式と役割を確認し、DBへの登録時にマスタと照合します。

`core party-balances example operations 2027-01` は未消込項目を取引先・科目・貸借別に集計します。締め後は確定済みの明細から集計し、取引先名は照会時のマスタ、科目名は月末時点の定義を参照します。取引先名が未登録でもIDと残高を表示します。明細管理対象外の仕訳は集計に含めません。

`core party-code example buyer:1 customer erp-demo` は顧客コードを返します。同じ会社の仕入先コードは supplier を指定します。実際のERPへの転記、統制勘定の設定、外部コードからのイベント自動変換は未実装です。

## 現段階の境界

単一DBの開発用CLIです。ルール登録は即時適用で、承認者の認証・権限分離・テナント隔離は未実装です。DBには所有者権限で接続しており、所有者はトリガーを無効化できます（ロール分離は Phase 2）。入力は受信したバイト列とハッシュ、正規化済み内容を保存します。再評価は現在の評価器で行い、評価器の版が異なる判断は再現不可として報告します。

汎用コアは旧配送デモの logistics_closes、消込処理、CSV、閲覧画面とは独立しています。同じ取引の両方の結果を合算しないでください。
