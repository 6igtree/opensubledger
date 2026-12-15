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

Compose では `core close` が Workflow を開始し、完了まで待ちます。先に受付結果だけを受け取るには末尾に `--async` を付けます。返された workflow_id と run_id を [Temporal UI](http://127.0.0.1:8233/) で確認できます。受付時点では締め未確定です。

- Workflow は MonthlyClose、キューは opensubledger-closing。履歴に渡す入力は法人ID・帳簿ID・会計月だけです。実行中の同一依頼は同じ Run に合流します。完了後の再依頼は新しい Run でDBを再確認し、同一月を重複登録しません。
- Activity は PostgreSQL の帳簿行をロックして締めを記録します。接続失敗などは最大8回試行します。存在しない帳簿は再試行しません。Workflow の期限は15分です。タイムアウトや通信断だけでDBの結果を判断せず、復旧後は同じキーで再実行してください。
- UI のポートは OSL_TEMPORAL_UI_PORT で変更できます。Temporal の gRPC は Compose 内部だけで公開します。開発サーバーは認証なしのため本番利用不可です。
- Go CLI 単体では TEMPORAL_ADDRESS を設定した場合のみ Temporal を使います。Worker は同じアドレスと OPENSUBLEDGER_DATABASE_URL を設定して `go run ./cmd/worker` で起動できます。アドレス未設定の同期 close は従来どおり直接DBへ接続します。Temporal 接続失敗時に自動で直接実行へ切り替えることはありません。
- `docker compose build app` の後に `scripts/test-temporal.sh` で、別の一時環境を使い、Worker 停止時の受付、Temporal 再起動、復旧後の件数を検証できます。

## 設定契約

- entity と book ごとに科目表とルール全体をまとめて版管理します。version は正整数、effectiveFrom は適用初日の YYYY-MM-DD です。同一版の同一設定は再登録可能です。変更には版と適用初日の両方を進めます。登録済みの仕訳や締め月に遡及する版は拒否します。
- accounts は一意な code、表示名 name、種別 type（asset / liability / equity / revenue / expense）を持ちます。数字だけのコードは引用符で囲みます。
- rules は id、event、purpose、任意の conditions、postings を持ちます。条件は attributes の文字列の完全一致で、全項目の一致が必要です。同じ event と purpose に対する条件の重複は登録できません。
- postings の amount は入力の amounts のキーです。計算式や任意コードは実行しません。JPY の正の整数のみを受け付けます。貸借の合計は各仕訳で符号付き64ビット整数の範囲に制限します。
- [イベント例](../examples/accounting/delivery.json) の date は呼び出し側が指定する会計日です。適用初日が会計日以前で最も新しい版を選びます。適用対象の全ルールを1トランザクションで処理し、該当なし・参照金額不足・貸借不一致なら登録しません。条件不一致の個別ルールは評価対象外です。後日確定した費用は別イベントIDで費用条件のみ成立させます。
- 受信キーは法人・帳簿・source・id です。再送時は保存済み結果を返し、同じキーで内容が変わった場合は拒否します。認識キーは法人・帳簿・subject・purpose です。subject は発行元をまたいで同じ経済事象を識別する値です。例として、定期売上には契約IDと対象月を組み合わせます。別通知で同じ認識キーを使うと登録全体が失敗します。
- close は指定月だけへの新規登録を禁止します。過去の全月を一括で閉じる機能や未処理チェックはありません。複数月を締めるときは個別に実行してください。

## 債権債務と消込

[設定例](../examples/open-items/policy.yaml) の仕訳行は item に open（発生）または settle（消込）を指定します。party はイベントの attributes から取引先IDを引くキーです。消込イベントの allocations に対象の subject・purpose・yen を明示します。同じ取引先の複数明細に配賦できます。自動突合は行いません。preview はDBの残高を照会せず、post 時に元取引と残額を確認します。

- `balances ENTITY BOOK YYYY-MM` は指定月末までの累計借方・累計貸方・借方差引と未消込明細を返します。科目集計は大きな金額を保つため10進文字列で返します。
- `journal ENTITY BOOK YYYY-MM` は当月の仕訳明細をCSVで出力します。締め後は保存済みの残高とCSVを読みます。導入前の締めで保存結果がない場合はエラーになります。
- CLIとWorkerを同じ版に更新して init を実行してください。締めは古い月から順に行います。締め済み月より前の未締め月への遡及登録は既存スナップショットに反映されません。

## 現段階の境界

単一DBの開発用CLIです。登録は即時適用で、承認・権限分離・テナント隔離は未実装です。入力は型付き構造体へ変換して保存し、YAMLやJSONの元バイト列は保存しません。再現には現在の評価器を使うため、実行コード自体の旧版再現は未対応です。

汎用コアの journal_entries は仕訳ごとに明細配列を持ちます。旧配送デモの logistics_closes、消込処理、CSV、閲覧画面とは独立しています。同じ取引の両方の結果を合算しないでください。既存データの自動移行はありません。
