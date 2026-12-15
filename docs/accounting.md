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
docker compose run --rm core post examples/accounting/delivery.json
docker compose run --rm core post examples/accounting/marketplace.json
docker compose run --rm core post examples/accounting/consulting.json
docker compose run --rm core close demo primary 2026-12
docker compose run --rm core show demo primary dispatch e1
docker compose run --rm core replay demo primary dispatch e1
```

配送は売上20,000円と費用15,000円の2仕訳、代理回収は借方10,000円と貸方9,000円・1,000円の複合仕訳、コンサルティングは検収売上75,000円の1仕訳になります。show は記録済みの入力と仕訳を返します。replay は当時の定義で再評価し保存結果と比較します。どちらも書き込みません。

自社の設定を使う場合、例えばホームディレクトリの accounting に policy.yaml と event.json を置き、読み取り専用でマウントします。設定ファイルをイメージに含める必要はありません。

```sh
docker compose run --rm -v "$HOME/accounting:/config:ro" core preview /config/policy.yaml /config/event.json
docker compose run --rm -v "$HOME/accounting:/config:ro" core rules apply /config/policy.yaml
docker compose run --rm -v "$HOME/accounting:/config:ro" core post /config/event.json
```

Go 1.26 以上の環境では `docker compose run --rm core` の部分を `go run ./cmd/opensubledger` に置き換えられます。validate と preview は Go 単体で動きます。DBを直接使う処理は環境変数 OPENSUBLEDGER_DATABASE_URL に PostgreSQL 接続先を指定します。

## 月次締めと Temporal

更新時は旧Workerの締め依頼を完了させてから、CLIとWorkerを同じ版に更新し、`core init` を再実行してください。新しいキューは opensubledger-closing-v2 です。単体CLIでも締めの申請と判断には TEMPORAL_ADDRESS が必要です。

1. `close demo primary 2026-12` は受付後すぐに run_id を返します。旧オプション --async も使えます。同じ月の実行中の申請は同じRunに合流します。締め済みなら新しいレビューは作りません。確定状況は balances の closed で確認できます。
2. Worker は準備時と承認時に当月の貸借合計と、登録時に固定した期待仕訳を検証します。順序・ルールID・認識目的・全明細（科目、借貸、金額、取引先、配賦等）を照合し、欠落・余分・内容差があれば確定しません。NO_POSTING の期待仕訳は空です。旧データで期待仕訳がない場合のみ当月分を保存済みルール版と現行評価器で再評価します。未消込残高は繰越可能です。
3. 返されたIDで `docker compose run --rm core review RUN_ID` を実行します。準備中は取得できません。イベント件数は月末までの累計、金額は当月分です。journal と balances で明細を確認します。
4. `docker compose run --rm core approve RUN_ID reviewer1` で承認、または `docker compose run --rm core reject RUN_ID reviewer1` で差し戻します。承認者IDは自己申告です。最初の有効な判断を採用し、受付後は review で結果を確認します。
5. 承認時に帳簿をロックし、件数・金額・残高と仕訳CSVのハッシュを再確認します。CLOSED のときだけ期間ロック・スナップショットと判断を同時に保存します。STALE（変更あり）と REJECTED（差し戻し）は未確定で終了するので、内容を確認して再申請します。

PENDING はDBに判断がない状態です。Workflowの期限は7日です。期限切れや障害時にも PENDING が残る場合があるため、[Temporal UI](http://127.0.0.1:8233/) で実行状態を確認してください。実行終了後は新しいRunで再申請できます。

- UI のポートは OSL_TEMPORAL_UI_PORT で変更できます。Temporal の gRPC は Compose 内部だけで公開します。開発サーバーは認証なしのため本番利用不可です。
- `docker compose build app` の後に `scripts/test-temporal.sh` で、別の一時環境を使い、Worker 停止時の受付、Temporal 再起動、復旧後の件数を検証できます。

## 設定契約

- entity と book ごとに科目表とルール全体をまとめて版管理します。version は正整数、effectiveFrom は適用初日の YYYY-MM-DD です。同一版の同一設定は再登録可能です。変更には版と適用初日の両方を進めます。登録済みの仕訳や締め月に遡及する版は拒否します。
- accounts は一意な code、表示名 name、種別 type（asset / liability / equity / revenue / expense）を持ちます。数字だけのコードは引用符で囲みます。
- rules は id、event、purpose、任意の conditions、postings を持ちます。条件は attributes の文字列の完全一致で、全項目の一致が必要です。同じ event と purpose に対する条件の重複は登録できません。
- postings の amount は入力の amounts のキーです。計算式や任意コードは実行しません。JPY の正の整数のみを受け付けます。貸借の合計は各仕訳で符号付き64ビット整数の範囲に制限します。
- [イベント例](../examples/accounting/delivery.json) の date は呼び出し側が指定する会計日です。適用初日が会計日以前で最も新しい版を選びます。適用対象の全ルールを1トランザクションで処理し、該当なし・参照金額不足・貸借不一致なら登録しません。条件不一致の個別ルールは評価対象外です。後日確定した費用は別イベントIDで費用条件のみ成立させます。
- 受信キーは法人・帳簿・source・id です。再送時は保存済み結果を返し、同じキーで内容が変わった場合は拒否します。認識キーは法人・帳簿・subject・purpose です。subject は発行元をまたいで同じ経済事象を識別する値です。例として、定期売上には契約IDと対象月を組み合わせます。別通知で同じ認識キーを使うと登録全体が失敗します。
- 初回は指定月より前に会計イベントがあると締められません。初回確定後は取引のない月も含め、翌月から順に締めます。初回より前の月に締め実績は作りませんが、累計残高の保護のため最新確定月以前には計上できません。
- 登録済みイベントの再送には元の判断を返します。最新確定月以前を指定した新規イベントは入力形式を検証し、仕訳を作らずに保留します。post と batch の呼び出し側は正常終了時も各結果の `action` を確認してください。`HELD` は受付状態で、`NO_POSTING` の会計判断とは区別します。バッチ内で他の入力にエラーがあれば保留もロールバックします。
- `docker compose run --rm core held demo primary 2026-12` は入力の会計日で絞り、元イベント、受信日時、受信時の最新確定月を返します。保留は show・trace・残高・締め件数には含めません。未解決保留による翌月締めの停止、承認付き訂正、保留解除は未実装です。

## 債権債務と消込

[設定例](../examples/open-items/policy.yaml) の仕訳行は item に open（発生）または settle（消込）を指定します。party はイベントの attributes から取引先IDを引くキーです。消込イベントの allocations に対象の subject・purpose・yen を明示します。同じ取引先の複数明細に配賦できます。自動突合は行いません。preview はDBの残高を照会せず、post 時に元取引と残額を確認します。

- `balances ENTITY BOOK YYYY-MM` は指定月末までの累計借方・累計貸方・借方差引と未消込明細を返します。科目集計は大きな金額を保つため10進文字列で返します。
- `journal ENTITY BOOK YYYY-MM` は当月の仕訳明細をCSVで出力します。締め後は保存済みの残高とCSVを読みます。導入前の締めで保存結果がない場合はエラーになります。
- CLIとWorkerを同じ版に更新して init を実行してください。既存の確定スナップショットは更新されません。旧版で締め月が飛んでいる場合や、初回確定月より前に登録済みイベントがある場合は次の締めを停止します。旧版で確定後に遡及登録した帳簿は個別に照合してください。

## 取引先マスタ

`core parties apply examples/open-items/parties.yaml` で法人内の全帳簿が共有する取引先を登録します。同一内容の再登録は可能です。役割と参照先は追加でき、ファイルから項目を消しても登録は残ります。名称の変更、コードの付け替え、同じ法人・接続先・役割でのコード重複はファイル全体を拒否します。先頭にゼロがあるコードは引用符で囲んでください。

[必須設定の例](../examples/open-items/strict.yaml)では、科目の counterparty.required が true のとき、仕訳行の party が指す属性に登録済みIDが必要です。role があればその役割も必要です。openItemManagement が true なら open または settle も必須です。プレビューは形式と属性を確認し、DBへの登録時にマスタと照合します。指定のない既存科目は従来どおり利用できます。

`core party-balances example operations 2027-01` は未消込項目を取引先・科目・貸借別に集計します。締め後は確定済みの明細から集計し、取引先名は照会時のマスタ、科目名は月末時点の定義を参照します。取引先名が未登録でもIDと残高を表示します。明細管理対象外の仕訳は集計に含めません。

`core party-code example buyer:1 customer erp-demo` は顧客コードを返します。同じ会社の仕入先コードは supplier を指定します。実際のERPへの転記、統制勘定の設定、外部コードからのイベント自動変換は未実装です。

## 現段階の境界

単一DBの開発用CLIです。ルール登録は即時適用で、承認者の認証・権限分離・テナント隔離は未実装です。入力は型付き構造体へ変換して保存し、YAMLやJSONの元バイト列は保存しません。再現には現在の評価器を使うため、実行コード自体の旧版再現は未対応です。

汎用コアの journal_entries は仕訳ごとに明細配列を持ちます。旧配送デモの logistics_closes、消込処理、CSV、閲覧画面とは独立しています。同じ取引の両方の結果を合算しないでください。既存データの自動移行はありません。
