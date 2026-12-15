# 会計コアを試す

利用企業の科目・仕訳ルールは任意のディレクトリで管理します。[設定例](../examples/accounting/policy.yaml) は開発用です。コアは examples/ を自動で読み込みません。実行時は PostgreSQL に登録した定義を使います。

## Docker での検証

リポジトリのルートで実行します。次の例は demo 法人の primary 帳簿に対して動きます。最後の close は取り消せないため検証用DBで実行してください。

```sh
docker compose build app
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

Go 1.25 以上の環境では `docker compose run --rm core` の部分を `go run ./cmd/opensubledger` に置き換えられます。validate と preview は Go 単体で動きます。ほかの処理は環境変数 OPENSUBLEDGER_DATABASE_URL に PostgreSQL 接続先を指定します。

## 設定契約

- entity と book ごとに科目表とルール全体をまとめて版管理します。version は正整数、effectiveFrom は適用初日の YYYY-MM-DD です。同一版の同一設定は再登録可能です。変更には版と適用初日の両方を進めます。登録済みの仕訳や締め月に遡及する版は拒否します。
- accounts は一意な code、表示名 name、種別 type（asset / liability / equity / revenue / expense）を持ちます。数字だけのコードは引用符で囲みます。
- rules は id、event、purpose、任意の conditions、postings を持ちます。条件は attributes の文字列の完全一致で、全項目の一致が必要です。同じ event と purpose に対する条件の重複は登録できません。
- postings の amount は入力の amounts のキーです。計算式や任意コードは実行しません。JPY の正の整数のみを受け付けます。貸借の合計は各仕訳で符号付き64ビット整数の範囲に制限します。
- [イベント例](../examples/accounting/delivery.json) の date は呼び出し側が指定する会計日です。適用初日が会計日以前で最も新しい版を選びます。適用対象の全ルールを1トランザクションで処理し、該当なし・参照金額不足・貸借不一致なら登録しません。条件不一致の個別ルールは評価対象外です。後日確定した費用は別イベントIDで費用条件のみ成立させます。
- 受信キーは法人・帳簿・source・id です。再送時は保存済み結果を返し、同じキーで内容が変わった場合は拒否します。認識キーは法人・帳簿・subject・purpose です。subject は発行元をまたいで同じ経済事象を識別する値です。例として、定期売上には契約IDと対象月を組み合わせます。別通知で同じ認識キーを使うと登録全体が失敗します。
- close は指定月だけへの新規登録を禁止します。過去の全月を一括で閉じる機能や未処理チェックはありません。複数月を締めるときは個別に実行してください。

## 現段階の境界

単一DBの開発用CLIです。登録は即時適用で、承認・権限分離・テナント隔離は未実装です。入力は型付き構造体へ変換して保存し、YAMLやJSONの元バイト列は保存しません。再現には現在の評価器を使うため、実行コード自体の旧版再現は未対応です。

汎用コアの journal_entries は仕訳ごとに明細配列を持ちます。旧配送デモの logistics_closes、消込処理、CSV、閲覧画面とは独立しています。同じ取引の両方の結果を合算しないでください。既存データの自動移行はありません。
