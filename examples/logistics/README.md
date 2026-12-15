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
| delivery.completed | delivery, shipper, carrier, fare, cost | 運賃・外注費は個別に省略可。省略分は確定まで保留 |
| fare.finalized | delivery, shipper, reference, amount | 未確定運賃を一度だけ計上 |
| cost.finalized | delivery, carrier, reference, amount | 未確定外注費を一度だけ計上 |
| fare.reduced | delivery, shipper, reference, amount | 当月に運賃を減額。未収残高を超える分は返金債務 |
| bank.refunded | delivery, shipper, reference, amount | 返金債務を消込 |
| invoice.issued | delivery, shipper, reference, amount | 1配送につき運賃全額の請求書1件を紐付け |
| bank.received | delivery, shipper, reference, amount | 売掛金を消込。分割入金可 |
| bank.paid | delivery, carrier, reference, amount | 未払金を消込。分割支払可 |
| period.closed | なし | 月末日を指定し、その月の対象を固定 |

配送完了を先に記録し、各月の最後に締め行を置きます。請求書発行と入金はどちらが先でも処理できます。銀行明細ごとに一意な reference を付けてください。例えば1月の入金を8,000円に変えると、1月末の売掛金は12,000円になります。

同じID・同じ内容の再送は無視します。IDの内容変更、配送の二重認識、取引先違い、過剰消込、締め済み月への新規追記はエラーです。全行を検証してから出力するため、後続月の入力不備でも処理を停止します。

## 合算請求と締め後訂正

[combined.jsonl](combined.jsonl) は、12月に2件の配送の運賃と外注費を異なる日に確定し、1月に25,000円を一括請求する例です。請求・入金・支払には delivery の代わりに allocations を指定できます。各要素に delivery と amount を持たせ、合計をイベントの amount と一致させます。異なる取引先の混在、同じ配送への重複配賦、残高超過は拒否します。

1月に d1 の運賃を2,000円減額します。19,000円入金済みのため、未収1,000円を減らし、差額1,000円を返金債務に計上します。外注費と12月の仕訳は変更しません。ここでは翌月調整が承認済みと仮定します。

## 制約

月ごとに月末締めが必須です。未確定の運賃・外注費が残ると締めは失敗します。各行は64 KiB未満、IDは英数字で始まる英数字と . _ : - の128文字以内です。入力順で処理するため、訂正・入出金は業務上の発生順に並べてください。

DBでは import 1回を単一トランザクションで処理します。月末ごとに全履歴を含む状態を保存する小規模検証用の構造です。大規模処理、複数帳簿、ルール版の移行は未対応です。入力に含まれない取引の検知には別途発行元の件数・合計との照合が必要です。
