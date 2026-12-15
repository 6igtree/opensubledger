# 配送1件の月次処理を試す

Go 1.22 以上を使い、リポジトリのルートで実行します。[入力例](events.jsonl)には12月と1月のイベントが入っています。

```sh
go run ./cmd/logistics journal 2026-12 examples/logistics/events.jsonl
go run ./cmd/logistics balances 2026-12 examples/logistics/events.jsonl
go run ./cmd/logistics journal 2027-01 examples/logistics/events.jsonl
go run ./cmd/logistics balances 2027-01 examples/logistics/events.jsonl
```

`journal` は指定月の仕訳、`balances` はその月末までの配送別売掛金・未払金と請求書番号を標準出力へCSVで返します。仕訳の1行は借方・貸方の組で、金額は両側に共通です。

| 日付 | イベント | 借方 | 貸方 | 金額 |
|---|---|---|---|---:|
| 12/15 | 配送完了 | 売掛金 | 運送売上 | 20,000円 |
| 12/15 | 同じ配送の外注費確定 | 外注費 | 未払金 | 15,000円 |
| 1/5 | 請求書発行結果の取込 | 仕訳なし | 請求番号を紐付け | — |
| 1/20 | 外注先への支払 | 未払金 | 普通預金 | 15,000円 |
| 1/31 | 荷主からの入金 | 普通預金 | 売掛金 | 20,000円 |

配送完了時に無条件の請求権が発生する契約を仮定しています。12月末の売掛金20,000円と未払金15,000円は翌月に繰り越されます。1月末は両方ともゼロです。請求書の発行時には売上を再計上しません。

## イベントの入力方法

UTF-8 の JSON Lines 形式で1行1イベントを記録します。共通の必須項目は `id`、`type`、`date`（会計日 YYYY-MM-DD）です。金額は正の整数円です。配送IDと取引先IDには同じ取引を通じて同じ値を使います。

| type | 追加項目 | 処理 |
|---|---|---|
| delivery.completed | delivery, shipper, carrier, fare, cost | 確定運賃・外注費を同時に計上 |
| invoice.issued | delivery, shipper, reference, amount | 1配送につき運賃全額の請求書1件を紐付け |
| bank.received | delivery, shipper, reference, amount | 売掛金を消込。分割入金可 |
| bank.paid | delivery, carrier, reference, amount | 未払金を消込。分割支払可 |
| period.closed | なし | 月末日を指定し、その月の対象を固定 |

配送完了を先に記録し、各月の最後に締め行を置きます。請求書発行と入金はどちらが先でも処理できます。銀行明細ごとに一意な reference を付けてください。例えば1月の入金を8,000円に変えると、1月末の売掛金は12,000円になります。

同じID・同じ内容の再送は無視します。IDの内容変更、配送の二重認識、取引先違い、過剰消込、締め済み月への新規追記はエラーです。全行を検証してから出力するため、後続月の入力不備でも処理を停止します。

**締めの制約**　実行ごとにファイル全体をメモリ上で再生します。元ファイルを書き換えると結果も変わります。DBによる期間ロック、締め版の永続化、改ざん検知は未実装です。
