# OpenSubledger

**業務イベントを、根拠を説明できる仕訳に変える。**

[English](README.md) · [使い方](docs/accounting.md) · [設計原則](VISION.md) · [用語](DOMAIN.md) · [設計と実装状況](ARCHITECTURE.md) · [ロードマップ](ROADMAP.md) · [参加方法](CONTRIBUTING.md)

OpenSubledger は、自社サービスと ERP の間に置くセルフホスト型の補助元帳です。サービスは「配送が完了した」といった事実だけを送ります。いつ、いくらを、どの科目に計上するかは、YAML で書いた会計方針が決めます。どの仕訳からも、元のイベントと適用した方針の版をたどれます。

> **開発者向け検証版・本番利用不可。** 対応通貨は JPY のみです。正式リリースまでは、スキーマやコマンドを移行手段なしで変更します。実データは使わないでください。製品名は商標の確認後に確定します。

## 1コマンドで試す

Go 1.26 以上があれば、データベースなしで動きます。

```sh
git clone https://github.com/6igtree/opensubledger && cd opensubledger
go run ./cmd/opensubledger preview examples/accounting/policy.yaml examples/accounting/marketplace.json
```

マーケットプレイスが10,000円を代理回収し、手数料1,000円を受け取る例です。[イベント](examples/accounting/marketplace.json)には事実だけを書きます（抜粋）。

```json
{
  "type": "transaction.recognized",
  "amounts": {"gross": {"value": "10000"}, "merchant_net": {"value": "9000"}, "commission": {"value": "1000"}},
  "attributes": {"model": "agency"}
}
```

[会計方針](examples/accounting/policy.yaml)で科目に対応付けます。

```yaml
- id: marketplace
  event: transaction.recognized
  purpose: agency_sale
  conditions: {model: agency}
  postings:
    - {account: psp, side: debit, amount: gross}
    - {account: ap, side: credit, amount: merchant_net}
    - {account: commission, side: credit, amount: commission}
```

結果は貸借の一致した仕訳になります（実際の出力は JSON）。

| 科目 | 借方 | 貸方 |
|---|---:|---:|
| PSP未収入金（`psp`） | 10,000 | |
| 未払金（`ap`） | | 9,000 |
| 手数料売上（`commission`） | | 1,000 |

## なぜ必要か

12月に配送し、1月に請求し、2月に入金される取引があります。事業者に支払った後で返金が起きることもあります。経理は、月を締めた後でも残高の理由を説明しなければなりません。

- **二重に計上しない**：同じ対象は、帳簿と目的ごとに一度だけ認識します。DB の制約で保証します。
- **上書きしない**：訂正は元の記録に結び付けて追記します。
- **根拠をたどれる**：判断した時点の方針の版で、同じ結果を再現できます。
- **月を締められる**：承認を受け、確定の直前にもう一度照合します。
- **業種を選ばない**：配送、マーケットプレイス、コンサルティングを同じ仕組みで扱います。

決済の実行、資金の預かり、税額の計算はしません。総勘定元帳の代わりにはならず、会計基準への準拠も保証しません。

## Go アプリに組み込む

業務データの更新と会計の登録が、同時に確定します。

```go
err := ledger.Transact(ctx, func(tx *opensubledger.Tx) error {
	if _, err := tx.Exec(ctx, "UPDATE deliveries SET status='completed' WHERE id=$1", id); err != nil {
		return err
	}
	_, err := tx.Submit(ctx, event)
	return err
})
```

[見本のアプリ](examples/embed/main.go)では、配送の完了、入金、月次締めまでを実行できます。PostgreSQL と [Temporal](https://temporal.io) が必要です。Temporal は承認待ちと再試行を受け持ちます。イベントの登録と仕訳は PostgreSQL だけで確定するので、Temporal が止まっていても受け付けられます。検証用の DB で試してください。

```sh
cd examples/embed
DATABASE_URL='postgres://postgres:test@localhost:5432/postgres?sslmode=disable' TEMPORAL_ADDRESS=localhost:7233 go run .
```

## 全体を動かす

Docker Compose で PostgreSQL、Temporal、Worker、デモ画面が起動します。

```sh
docker compose up -d --build
docker compose run --rm core init
docker compose run --rm core rules apply examples/accounting/policy.yaml
docker compose run --rm core submit examples/accounting/delivery.json
docker compose run --rm core balances demo primary 2026-12
```

月次締め、部分入金、訂正、遅延の扱いは[会計コアを試す](docs/accounting.md)へ。配送とマーケットプレイスのデモ画面は[デモの詳細](docs/demos.md)にまとめています。

## 仕組み

Go が方針を評価し、PostgreSQL のトランザクションで仕訳を記録します。会計記録の正本はすべて PostgreSQL にあります。Temporal は待機、承認、再試行の進行だけを受け持ちます。

- 設計判断（ADR）：[会計イベント](docs/adr/0003-accounting-events.md) · [認識ポリシー](docs/adr/0004-recognition-policy.md) · [認識系列](docs/adr/0005-recognition-series.md) · [会計日と締め](docs/adr/0006-accounting-dates-and-periods.md) · [DB権限](docs/adr/0007-database-privileges.md) · [帳簿ごとの処理](docs/adr/0008-per-book-processing.md) · [組み込む側のトランザクション](docs/adr/0009-caller-transaction.md) · [公開 Go パッケージ](docs/adr/0010-public-package.md)

## 参加する

コード、翻訳、会計方針の例を歓迎します。日本語でも英語でもかまいません。[CONTRIBUTING.md](CONTRIBUTING.md) を参照してください。脆弱性の報告方法は [SECURITY.md](SECURITY.md) にあります。

## ライセンス

[Apache License 2.0](LICENSE)
