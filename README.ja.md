# OpenSubledger

[English](README.md) · [設計原則](VISION.md) · [用語](DOMAIN.md) · [設計と実装状況](ARCHITECTURE.md) · [ロードマップ](ROADMAP.md)

The accounting infrastructure between your product and your ERP.

OpenSubledger は、経済事象を整合性のある、追跡・監査可能な会計記録へ変換するセルフホスト型の会計基盤を目指しています。業務イベントを起点に、売上・費用の認識から債権債務、精算、月次締め、会計伝票の出力までを追跡します。

売上を認識する日、請求書を発行する日、実際にお金が動く日はそれぞれ異なります。OpenSubledger はこれらを別々に記録し、既存の決済・請求サービスを使い続けながら、元取引にさかのぼって月末残高を説明できることを目指します。

**開発者向け検証版・本番利用不可。** 現在は税を省略したJPYのサンプルを Docker Compose または Go CLI で検証できます。名称とOSSライセンスは未確定です。

## 会計ルールを試す

科目と仕訳ルールをYAMLに定義し、業務イベントをJSONで渡します。次の例では決済額10,000円を事業者未払9,000円と手数料売上1,000円に分けます。

```sh
docker compose up -d --build
docker compose run --rm core preview examples/accounting/policy.yaml examples/accounting/marketplace.json
```

[配送](http://127.0.0.1:8096/patterns) と [代理回収](http://127.0.0.1:8096/marketplace) を同じ画面で比較できます。[ダッシュボード設定](docs/dashboard.md) で業務区分と集計列を指定できます。

[設定・登録・再現の手順](docs/accounting.md) で、外部ファイルの読み込み、PostgreSQLへの版登録、仕訳の保存、月次ロック、過去の仕訳の検証を試せます。既存の配送デモと月次画面は別系統です。

### Temporal で月次締めを実行する

Compose 起動時に Temporal 開発サーバーと締め専用 Worker が立ち上がります。会計コアの `close` で締めを申請します。`review RUN_ID` で照合結果を確認し、`approve RUN_ID reviewer1` で承認します。Worker が再照合し、変更がなければ締めを確定します。[初期設定と実行手順](docs/accounting.md) · [Temporal UI](http://127.0.0.1:8233/)

前述の preview や仕訳登録は直接実行します。配送専用デモの締め処理には Temporal を使用していません。

### 未消込明細と月末残高

[取引履歴のサンプル](examples/payment-events/README.md) では、後払いの決済失敗と前払いを比較できます。決済実行と再試行は外部の決済基盤が担当します。OpenSubledger は単独で利用でき、仕訳を作らなかった理由も確認できます。

[共通コアのサンプル](examples/open-items/README.md) で部分入金と支払を、[8つのユースケース](examples/scenarios/README.md) で同一スキーマによる会計判断を検証できます。正式リリース前はDBの移行を提供しないため、スキーマ変更後は開発用DBを作り直してください。月次締めは期間ロックと同時に残高と仕訳CSVを保存します。

### 取引先別残高

[取引先マスタ](examples/open-items/parties.yaml)に名称、役割、外部コードを登録します。[取引先別残高](http://127.0.0.1:8096/parties)では、月末の売掛金や未払金を明細まで確認できます。[実行例](README.md#who-owes-whom) · [設定方法](docs/accounting.md#取引先マスタ)

## 2つのユースケース

| | B2B配送・翌月請求 | 代理回収型マーケットプレイス |
|---|---|---|
| 開発順 | 最初のMVP | MVP直後の実装対象 |
| 取引 | 配送料20,000円、外注費15,000円 | 決済額10,000円、手数料1,000円 |
| 月末に残るもの | 荷主への売掛金と外注先への未払金 | PSP未収入金と事業者未払金 |
| 翌月以降の処理 | 請求、外注先支払、荷主入金、消込 | PSP入金、事業者支払、振込後の返品、次回精算での相殺 |
| 現在試せること | 業務イベントから仕訳と月末残高を生成 | ルールによる初回仕訳と固定例の月別出力 |

両方の初回仕訳は同じ会計コアで生成できます。業種ごとに異なる認識条件や金額の内訳は、業務イベントと会計ルールで表現します。

## Docker Compose で起動する

リポジトリのルートで実行します。Go のインストールは不要です。

```sh
docker compose up -d --build
docker compose run --rm app import examples/logistics/combined.jsonl
```

[月次確認を開く](http://127.0.0.1:8096/?month=2027-01)。2件の配送に対する合算請求と入金、締め後の減額を追えます。1月末の配送 d1 に返金債務1,000円、d2 に売掛金1,000円が残り、2月に両方解消します。取込前は[トップ](http://127.0.0.1:8096/)に手順が表示されます。

```sh
docker compose run --rm app journal 2027-01
docker compose run --rm app balances 2027-01
docker compose run --rm --entrypoint /demo app 2026-12
docker compose down
```

- db は PostgreSQL 17、app はテーブル作成後に正常終了する CLI、review は閲覧用サーバーです。Temporal は開発用の SQLite 履歴を temporaldata、会計データは pgdata に保存します。停止後も名前付きボリュームにデータが残ります。再開は `docker compose up -d` です。
- 画面は認証なしのローカル検証用です。DBのパスワードも開発用です。公開環境や実データには使用しないでください。ポートは `OSL_PORT` で変更できます。
- 同じイベントの再取込は無視します。別のサンプルは同じ月を含むので、下記のファイルモードで試してください。手元のファイルを取り込む場合は `docker compose run --rm -v "$PWD/input.jsonl:/input.jsonl:ro" app import /input.jsonl` を使います。

## Go CLI でファイルを試す

Go 1.26 以上で実行します。このモードではDBへの書き込みはありません。

### 配送のイベントから仕訳を生成する

```sh
go run ./cmd/logistics journal 2026-12 examples/logistics/events.jsonl
go run ./cmd/logistics balances 2027-01 examples/logistics/events.jsonl
```

12月に売上と外注費を計上し、1月の請求書発行時には売上を再計上しません。入出金後は売掛金・未払金ともにゼロになります。[イベントの形式と実行例](examples/logistics/README.md)

### マーケットプレイスの仕訳を追う

```sh
go run ./cmd/demo 2026-12
go run ./cmd/demo 2027-01
go run ./cmd/demo 2027-02
```

振込後に2,000円の返品が発生し、事業者への返還請求1,800円を次回精算で回収する例です。現在は[入力済みの仕訳](examples/journal.csv)を検査します。精算・返品・相殺までの自動化はMVP直後に実装する予定です。[仕訳の内訳と残高](DOMAIN.md)

## 検証範囲と今後の開発

`go test ./...` で両シナリオのテストを、`go vet ./...` で静的検査を実行できます。

PostgreSQLモードでは1帳簿の締め取込を直列化し、月ごとに業務イベント・残高・ルール版・仕訳と残高のCSVを保存します。締め済み月はCLIから更新できません。ファイルモードは毎回入力を再計算します。再締め、承認者の認証・権限分離、既存アプリへの組み込み、実送金、請求書発行、ERP転記は未実装です。

DB統合テストは専用のPostgreSQL接続先を `OPENSUBLEDGER_TEST_URL` に設定して `go test -race -count=1 ./...` を実行します。テストごとに一時スキーマを作成し終了時に削除します。未設定時はDBテストをスキップします。金額の生成テストは `go test ./internal/logistics -fuzz=FuzzReduction -fuzztime=10s` です。

- [プロダクトの目的](VISION.md)
- [ロードマップと受入条件](ROADMAP.md)
- [アーキテクチャ案](ARCHITECTURE.md)
- [最初の2シナリオの実装順](docs/adr/0002-logistics.md)
- 設計判断（ADR）：[会計イベント](docs/adr/0003-accounting-events.md) · [認識ポリシー](docs/adr/0004-recognition-policy.md) · [認識系列](docs/adr/0005-recognition-series.md) · [会計日と締め](docs/adr/0006-accounting-dates-and-periods.md) · [DB権限](docs/adr/0007-database-privileges.md) · [帳簿ごとの処理](docs/adr/0008-per-book-processing.md)
