# 8つのユースケースを同じ契約で処理する

会計イベントの契約（[AccountingEvent](../../proto/opensubledger/v1alpha1/event.proto)）と1つの帳簿方針（[policy.yaml](policy.yaml)）で、業種の異なる8つの事象を処理する例です。コアに業務固有の項目や分岐はありません。業務の違いはイベントの金額名・役割・対象範囲と、方針のルールにだけ現れます。金額は架空のJPYで、会計処理の推奨ではありません。

| ファイル | 事象 | 結果 |
|---|---|---|
| [01-delivery.jsonl](01-delivery.jsonl) | 配送完了。続けて請求システムから同じ配送の通知 | 売上20,000円と外注費15,000円を認識。2通目は COVERAGE_CONFLICT で保留し、二重計上しない |
| [02-campaign-rebate.jsonl](02-campaign-rebate.jsonl) | 12月分のキャンペーン還元金（1万件・100万円）を1月に確定。翌日に別IDで再送 | scope 方式で `beneficiary=partner:1\|campaign_id=winter\|period=2026-12` を認識。再送は保留 |
| [03-marketplace.jsonl](03-marketplace.jsonl) | マーケットプレイスの代理回収 | PSP未収10,000円、事業者未払9,000円、手数料1,000円 |
| [04-payment-failed.jsonl](04-payment-failed.jsonl) | 決済失敗 | NO_POSTING_REQUIRED。理由と方針版を残し、債権は維持 |
| [05-partial-payment.jsonl](05-partial-payment.jsonl) | 配送代金の一部入金 | 売掛金20,000円のうち12,000円を消込。残り8,000円 |
| [06-correction.jsonl](06-correction.jsonl) | 配送運賃の減額訂正 | 元イベントを `corrects` で参照し、2,000円の減額を新しい認識として追加（売掛金の残りは6,000円）。確定済みの仕訳は変更しない |
| [07-late-event.jsonl](07-late-event.jsonl) | 12月締め後に届いた12月28日の配送（8,000円） | CLOSED_PERIOD で保留。12月の残高は変わらない |
| [08-external-tax.jsonl](08-external-tax.jsonl) | 請求システムが計算した税額付きの請求 | 税込22,000円を、売上20,000円と仮受消費税等2,000円に分けて計上。税率・計算主体・確定状態は原本に残る |

## 実行

```sh
docker compose up -d --build
docker compose run --rm core init
docker compose run --rm core types apply examples/event-types.yaml
docker compose run --rm core rules apply examples/scenarios/policy.yaml
docker compose run --rm core submit examples/scenarios/01-delivery.jsonl
docker compose run --rm core submit examples/scenarios/03-marketplace.jsonl
docker compose run --rm core submit examples/scenarios/04-payment-failed.jsonl
```

12月の重複通知は、元の配送と対象・金額を確認してから解決します。

```sh
docker compose run --rm core unresolved demo primary 2026-12
docker compose run --rm core resolve demo primary billing notice-1001 1 duplicate-1001 dismiss 0 reviewer1 "dispatch/d1 の計上済み通知と確認"
```

ここで12月を締めます（`close demo primary 2026-12`、[手順](../../docs/en/guide.md#review-and-close-december)）。続けて残りを登録します。

```sh
docker compose run --rm core submit examples/scenarios/02-campaign-rebate.jsonl
docker compose run --rm core submit examples/scenarios/05-partial-payment.jsonl
docker compose run --rm core submit examples/scenarios/06-correction.jsonl
docker compose run --rm core series demo primary dispatch d1 sales
docker compose run --rm core submit examples/scenarios/07-late-event.jsonl
docker compose run --rm core submit examples/scenarios/08-external-tax.jsonl
docker compose run --rm core held demo primary 2026-12
docker compose run --rm core balances demo primary 2027-01
```

同じ手順と期待値を [TestScenarios](../../internal/accounting/scenario_test.go) で検証しています。

## この例で扱わないこと

- [売上系列](../../docs/accounting.md)では減額後の残額を検査します。保留の解決と承認付き再認識は未実装です。
- 税額の計算・検証はしません。税額は上流から受け取り、方針が科目に振り分けるだけです。
