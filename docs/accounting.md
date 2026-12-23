# 会計コアを試す

利用企業の科目・仕訳ルールは任意のディレクトリで管理します。[設定例](../examples/accounting/policy.yaml) は開発用です。コアは examples/ を自動で読み込みません。実行時は PostgreSQL に登録した定義を使います。

## Docker での検証

リポジトリのルートで実行します。次の例は demo 法人の primary 帳簿に対して動きます。最後の close は取り消せないため検証用DBで実行してください。

```sh
docker compose up -d --build
docker compose run --rm core init
docker compose run --rm core rules validate examples/accounting/policy.yaml examples/event-types.yaml
docker compose run --rm core preview examples/accounting/policy.yaml examples/accounting/marketplace.json
docker compose run --rm core types apply examples/event-types.yaml
docker compose run --rm core rules apply examples/accounting/policy.yaml
docker compose run --rm core submit examples/accounting/delivery.json
docker compose run --rm core submit examples/accounting/marketplace.json
docker compose run --rm core submit examples/accounting/consulting.json
docker compose run --rm core close demo primary 2026-12
docker compose run --rm core show demo dispatch e1
docker compose run --rm core replay demo primary dispatch e1
```

配送は売上20,000円と費用15,000円の2認識、代理回収は借方10,000円と貸方9,000円・1,000円の複合仕訳、コンサルティングは検収売上75,000円の1認識になります。show は記録済みの入力と帳簿ごとの処理状態・判断・認識・仕訳を返します。replay は記録時の方針版で再評価し保存結果と比較します。評価器の版が異なる判断は再現できないと報告します。どちらも書き込みません。

自社の設定を使う場合、例えばホームディレクトリの accounting に event-types.yaml、policy.yaml、event.json を置き、読み取り専用でマウントします。設定ファイルをイメージに含める必要はありません。

```sh
docker compose run --rm -v "$HOME/accounting:/config:ro" core preview /config/policy.yaml /config/event.json
docker compose run --rm -v "$HOME/accounting:/config:ro" core types apply /config/event-types.yaml
docker compose run --rm -v "$HOME/accounting:/config:ro" core rules apply /config/policy.yaml
docker compose run --rm -v "$HOME/accounting:/config:ro" core submit /config/event.json
```

Go 1.26 以上の環境では `docker compose run --rm core` の部分を `go run ./cmd/opensubledger` に置き換えられます。validate と preview は Go 単体で動きます。DBを使う処理は、ロールごとの接続先を環境変数で指定します。`init` は OPENSUBLEDGER_ADMIN_URL（ロールを作成でき osl_owner になれる管理者）、`approve`・`reject`・`approve-reinstatement`・`reject-reinstatement`・`withdraw-reinstatement`・`dismiss-conflict` は OPENSUBLEDGER_APPROVER_URL（osl_approver）、その他は OPENSUBLEDGER_DATABASE_URL（osl_app）です。`init` は osl_owner・osl_app・osl_approver がなければログインなしで作成し、スキーマのすべてのオブジェクトを osl_owner の所有にします。ログインの付与は環境ごとに行います。Compose は [scripts/postgres-roles.sql](../scripts/postgres-roles.sql) で開発用のログインを作ります。

## イベントの種類の登録

送信するイベントの種類を、方針より先に登録します。種類には、使える金額・属性・取引先の役割・管理会計軸の名前と必須かどうか、対象範囲、消込、対象期間、訂正・取消の別を書きます。項目の説明は [EventType](../proto/opensubledger/v1alpha1/event_type.proto)、記入例は [examples/event-types.yaml](../examples/event-types.yaml) にあります。種類は全法人で共通です。

```yaml
- type: delivery.completed
  description: A delivery was completed.
  coverage: COVERAGE_KIND_ITEMS
  settlements: PRESENCE_FORBIDDEN
  period: PRESENCE_FORBIDDEN
  amounts:
    - {name: fare, required: true, description: Price charged to the customer.}
    - {name: cost, description: Amount owed to the carrier.}
  attributes:
    - {name: cost_status, allowedValues: [finalized, pending]}
  partyRoles:
    - {name: customer}
```

- **受信時。** 宣言にない名前、必須項目の不足、許可していない値があるイベントを、理由を付けて拒否します。たとえば `fare` を `fair` と書き間違えると、その場で送信側に返ります。
- **方針の登録時。** 未登録の種類や宣言にない名前を参照する方針を拒否します。問題はまとめて表示します。`rules validate POLICY.yaml EVENT_TYPES.yaml` を使うと、DB なしで同じ検査ができます。`preview` は種類を検査しません。
- **登録後の変更。** 任意の名前と、許可する値の追加、説明の修正だけができます。それ以外は新しい種類として登録してください。キューに残っているイベントが無効になるのを防ぐためです。同じ内容の再登録は何も変えません。変更の履歴は改訂として残ります。

登録済みの種類は `types list` で確認できます。

## 登録済みイベントと内容が異なる再送

例として demo 法人の dispatch が e1 の運賃を20,000円から23,000円に変え、同じIDで再送した場合、その再送を拒否します。登録済みの原本・仕訳は残り、再送分は別表に保存されます。同じ入力に含まれる他のイベントは登録します。

submit は1件ごとに登録を確定し、結果を入力順に返します。`accepted` は登録済みで、帳簿の保留や失敗もここに含みます。`rejected` は、イベントか設定を直すまで、再送しても成功しないものです。理由は `INVALID`（契約違反、または登録した種類に合わない）、`UNKNOWN_TYPE`（種類が未登録）、`UNHANDLED`（扱う帳簿がない）、`CONFLICT`（登録済みの内容と異なる）です。拒否が1件でもあれば終了コードは0以外です。通信エラーなどで結果を受け取れなかったときは、同じ入力を再送できます。登録済みのイベントには保存した結果を返します。

1. `docker compose run --rm core quarantine demo primary 2026-12` で、対象月末までの原本と再送、両者のハッシュ、受信時刻、却下履歴を確認します。原本と再送の発生日時（帳簿のタイムゾーン）と、帳簿が原本に記録した会計日のうち、最も早い日付で判定します。過去月も含め、同じ法人の全帳簿で影響を検査します。
2. 上流と照合し、**再送が誤りだと確認できた場合のみ**、承認者が下記の DIGEST を該当行の `digest` に置き換えて実行します。正規化した内容から DB が計算した値です。

   ```sh
   docker compose run --rm core dismiss-conflict demo dispatch e1 DIGEST reviewer1 "発行元の確定運賃20,000円を確認"
   ```

3. 却下は法人共通で、確認した内容だけに適用されます。同じ内容の再送は引き続き拒否し、同一の隔離案件を再作成しません。別の変更内容には個別の確認が必要です。原本自体が誤っている場合は未解決のまま調査してください。却下コマンドは原本を置換せず、訂正仕訳も生成しません。

隔離した再送と原本の双方に帳簿の会計日基準を適用し、記録済み会計日も含めて最も早い月から未解決案件が締めを止めます。審査中に隔離・却下が発生した場合も、承認した内容から変わるため確定時に STALE となります。既存の確定月は変更しません。別IDによる認識範囲の重複（COVERAGE_CONFLICT）は従来どおり帳簿別の HELD です。

対象は契約と登録した種類を満たす入力と登録済み原本との衝突です。同じ入力の中で同じキーの内容が異なる場合は、先のものを登録し、後のものを隔離します。開発用DBの既存スキーマは init で更新されないため、新規DBで検証してください。

## 認識系列と金額の確認

[共通シナリオ](../examples/scenarios/README.md)で配送、部分入金、減額を登録後、次のコマンドで認識系列を取得します。起点と訂正のどちらを指定しても、同じ履歴を登録順で返します。

```sh
docker compose run --rm core series demo primary dispatch d1 sales
docker compose run --rm core series demo primary billing adjust-1 sales
```

| 記録 | 認識額への影響 effect | 売上の系列残額 balance | 売掛残額（balancesで確認） |
|---|---:|---:|---:|
| 配送完了 | +20,000 | 20,000 | 20,000 |
| 12,000入金 | 売上系列への追加なし | 20,000 | 8,000 |
| 2,000減額 | −2,000 | 18,000 | 6,000 |

[方針例](../examples/scenarios/policy.yaml)の recognition で `measure: {accounts: [revenue], side: credit}` を指定すると、売上科目の貸方から借方を引いた純額が effect になります。amount は絶対値です。税等を含む仕訳全体では貸借一致を別途検証します。測定科目を省略した目的は借方合計で初回認識のみ行います。登録済みの測定定義は変更できません。

- ルールの purpose は初回と同じにします。訂正は `series: {op: adjust, target: sales, amount: reduction, direction: decrease}` とし、入力の references で初回イベントを corrects として1件指定します。新しい coverage を指定しません。増額は increase と理由 attributes.reason_code が必要です。
- 全額取消は `series: {op: reverse, target: sales, amount: cancellation, direction: decrease}` と reverses 参照を使います。イベントの `amounts` 全体を省略すると、帳簿・認識目的ごとに直前の系列残額を使います。省略できるのは、各取消ルールの全明細がそのルールの `series.amount` だけを使う場合です。売上・税・税込総額など複数の金額を使う場合はすべてを明示してください。省略すると FAILED になります。税額は外部で計算します。残額がゼロなら保留します。金額を明示する場合は指定した項目が必要で、残額と異なる取消額は保留します。取消後も初回キーは保持されます。
- 残額を超える減額、残額をゼロにする部分減額、残額と一致しない全額取消は SERIES_BALANCE_CONFLICT で保留します。直前の計上より早い会計日は SERIES_DATE_CONFLICT で保留します。
- 原イベントが未着、または対象帳簿の処理が未解決で初回認識がない間は WAITING_DEPENDENCY となります。対象目的の初回認識ができると自動で再処理します。対象帳簿の処理対象外、却下済み、処理完了後も対象の初回認識がない場合は SERIES_ORIGIN_MISSING で保留します。preview は方針と入力だけを検証し、DBにある原認識・残額の照合は submit 時に行います。
- 訂正・取消による配賦は、同じ系列の初回認識または訂正で開いた明細に限定します。全額取消と再認識では新しい未消込項目を作れません。

### 訂正で生じた未消込項目

訂正ルール（`op: adjust`）の明細に `item: open` と `party` を指定します。増額時は追加の売掛金、回収済みの売上の減額時は返金債務などを作れます。どの科目に計上するかは方針で定めます。入金状況に応じた自動振替は行いません。

`balances` の `open_items[].keys` にある `adjustment/発行元/イベントID` を配賦先に使います。たとえば発行元 product、ID extra の訂正で売掛金が2,000円増え、そのうち500円を回収した場合は次のように指定します。

```json
{"settlements":[{"adjustment":{"source":"product","eventId":"extra"},"amount":"500"}]}
```

訂正分の未消込残高は1,500円になり、元の売掛金の残高は変わりません。このキーは消込専用で、Registry の認識対象は増えません。配賦先の訂正が未着なら依存待ちになります。

## 入金差額と消込

[方針例](../examples/open-items/policy.yaml)では、12月の売掛金20,000円のうち1月に12,000円を回収し、2月に残り8,000円を消し込みます。2月は次のどちらか一方を使います。

| 入金イベント | 借方 | 貸方 |
|---|---|---|
| [手数料控除](../examples/open-items/receipt-fee.json) | 普通預金7,700円、支払手数料300円 | 売掛金8,000円 |
| [過入金](../examples/open-items/receipt-excess.json) | 普通預金8,500円 | 売掛金8,000円、預り金500円 |

消込額は `applied`、実入金額は `received`、手数料は `fee`、超過額は `excess` として上流が明示します。過入金分は取引先別の未消込項目として残ります。一部入金は配賦した金額だけを消し込み、未回収分を繰り越します。

消込明細の金額と配賦合計が異なる場合や、消込を含む仕訳の貸借が一致しない場合は、対象帳簿で `HELD / SETTLEMENT_DIFFERENCE` になります。`show` の `hold.difference` でルール、通貨、消込額、配賦合計、借方・貸方合計を確認できます。判断・仕訳・配賦・認識キーは作らず、未解決の間は締めを止めます。配賦の指定漏れや残高を超える配賦は FAILED、配賦先の未着は WAITING_DEPENDENCY です。

誤った入金通知を受けた場合は、原本を確認して承認者が [理由付きで却下](#遅延と未解決案件)し、訂正した内容を新しいイベントIDで送ります。保留された通知の認識キーは再利用できます。

## 全額取消後の再認識

[サンプル](../examples/series)では、100,000円の売上を全額取り消し、証憑を確認して80,000円で再認識します。新しいスキーマで初期化した検証用DBを使います。初回仕訳または訂正で未消込項目を扱う系列は対象外です。

```sh
docker compose run --rm core types apply examples/event-types.yaml
docker compose run --rm core rules apply examples/series/policy.yaml
docker compose run --rm core submit examples/series/original.json
docker compose run --rm core submit examples/series/cancel.json
docker compose run --rm core request-reinstatement primary examples/series/restore.json
docker compose run --rm core reinstatement series_demo restore
```

全額取消の例では、上記の cancel.json の代わりに [cancel-remaining.json](../examples/series/cancel-remaining.json) を使うと、金額を省略できます。両者のイベントIDは同じなので、どちらか一方を送信します。10万円の認識を2万円減額していれば、取消額は8万円です。DBを参照しない preview では金額を明示してください。replay は再認識後も元の取消直前の残額を参照します。

申請は帳簿ごとに行います。予約済みの発行元 `osl.reinstatement` と法人内で一意な操作IDを使います。通常の submit では受け付けません。初回イベントへの corrects 参照、証憑への supports 参照（document または external）、attributes.reason_code が必須です。証憑の実在と内容は担当者が確認してください。

承認者は対象の取消ID、理由、金額、方針版、予定仕訳を確認し、以下の DIGEST を照会結果の digest に置き換えます。承認には osl_approver を使います。reviewer1 は自己申告の識別子です。却下する場合は approve-reinstatement を reject-reinstatement に替え、計上を省きます。

```sh
docker compose run --rm core approve-reinstatement series_demo restore DIGEST reviewer1
docker compose run --rm core post-reinstatement series_demo restore
docker compose run --rm core series series_demo primary projects e3 service_revenue
```

申請と承認はDBに保存され、計上時に内部イベントと仕訳を同時に確定します。通信断後は同じ操作IDで再実行できます。対象月までに PENDING（未承認）または APPROVED（承認後、未計上）の申請があると締めは止まります。先に別の再認識が計上された場合や、対象日に適用される方針版が変わった場合は STALE となり、その承認は再利用できません。

承認後・計上前に金額や証憑の誤りが判明した場合は、承認者が理由を付けて取り下げます。承認の記録は変えずに取り下げを追記し、申請は WITHDRAWN となって計上できず、締めも止めません。取り下げの記録は締めのダイジェストに含まれます。

```sh
docker compose run --rm core withdraw-reinstatement series_demo restore DIGEST reviewer1 "証憑の金額は70,000円"
```

却下・失効・取り下げの後に改めて申請する場合は新しい操作IDを使います。

再認識後にもう一度全額取消する場合は、金額指定の有無を問わず、初回イベントへの `reverses` に加えて最新の再認識イベントへの `relates_to` が必要です。[取消例](../examples/series/cancel-restored.json)では発行元に `osl.reinstatement`、ID に `restore` を指定します。複数の帳簿・認識目的にまたがる場合は、同じ原イベントの各系列の最新再認識IDをそれぞれ指定します。対象が異なる場合や参照が不足する場合は SERIES_GENERATION_CONFLICT で保留します。同じ操作の再送では元のイベントIDを維持してください。

## 遅延と未解決案件

帳簿の YAML の `dateBasis` は既定で `occurrence`（帳簿の現地発生日）です。`source_period_end` ではイベントの `period` の終了日時を含めず、その直前の日付を使います。期間のないイベントは発生日を使います。方針版を選ぶ前に会計日を一意に決めるため、同じ帳簿では基準を固定します。

[シナリオ例](../examples/scenarios)の12月締め後、12月28日発生の配送 d2 を1月10日付で計上する例です。承認者は原本・保留理由・対象日・方針版を確認して resolve を実行し、アプリ側が同じ操作IDと版で retry します。

```sh
docker compose run --rm core unresolved demo primary 2027-01
docker compose run --rm core resolve demo primary dispatch d2 1 late-d2 2027-01-10 1 reviewer1 "締め後に届いた配送を1月に計上"
docker compose run --rm core retry demo primary dispatch d2 late-d2 1
docker compose run --rm core show demo dispatch d2
```

resolve の引数は法人、帳簿、発行元、イベントID、現在の試行番号、操作ID、会計日、方針版、承認者、理由です。接続は OPENSUBLEDGER_APPROVER_URL を使い、承認者名は自己申告です。承認後も計上完了まで締めは止まります。適用版が変われば新しい操作IDで再承認してください。同じ保留の同じ試行については最新の承認だけが有効です。古い操作IDで再送しても承認は復活しません。retry は確定した試行時点の結果を返し、show はその後の解決も含めて表示します。原本、保留時の会計日、承認理由・接続者と確定した判断は show で追跡できます。

誤送信等で計上しない場合は日付と版に `dismiss 0` を指定します。元の試行は保持されます。認識範囲の重複では保留した判断の `hold.expected` と単一の既存イベントの全認識を照合します。目的・対象キー・金額・明細を比較し、ルールIDだけの変更は許容します。別IDの重複を却下するときは、`amounts.*.value` と `allocations[].amount` を厳密な数値で比較するため、`"8000"` と `"8000.00"` は同額です。配賦先・目的・順序は照合します。原本は変更せず、同じ発行元・イベントIDで金額の表記を変えた再送は引き続き隔離します。新しい認識目的が増えた場合や、部分重複や金額の差異は却下できません。未解決のまま再締めが必要な案件も締めを止めます。unresolved は対象月以前のイベントを返します。隔離案件と再認識申請は別途確認してください。

## 新しい帳簿への過去イベント取込

帳簿を追加しても、既存の原本は自動で計上されません。登録済みの原本から対象を選び、追加先の帳簿だけで初回の処理を実行できます。元の帳簿の判断や受信記録は変わりません。

上の検証例で demo 法人のコンサルティングを受信した後、方針例の `book: primary` を `book: secondary` に変更したコピーを作り、`rules apply` で登録します。次の例は secondary の2026年12月分を方針版1で取り込みます。

```sh
docker compose run --rm core backfill demo secondary dec-consulting 2026-12-01 2026-12-31 consulting.accepted 1
docker compose run --rm core backfill-status demo dec-consulting
docker compose run --rm core show demo projects e3
docker compose run --rm core unresolved demo secondary 2026-12
```

- 引数は法人、帳簿、操作ID、開始日、終了日、イベント種別、方針版の順です。開始日と終了日を含む帳簿の会計日で絞ります。開始日は最初の方針の有効日以降にします。
- 依頼時に対象の原本を固定します。既に対象帳簿の試行がある原本と承認付き再認識の内部イベントは除外します。別の取込が同じ原本を同じ帳簿で処理待ちにしている場合は依頼全体を拒否します。訂正・取消は原認識の取込を先に依頼してください。
- 同じ原イベント・認識目的の訂正と取消は、取込対象に登録済みのものを会計日、発生時刻の順に処理します。関連する取込は先行分から依頼してください。未依頼のイベントや将来届くものは順序判定の対象外です。
- 通常の `submit` や `retry` でも、同じ帳簿・原イベント・認識目的の先行分が過去取込待ちまたは未解決の間は `WAITING_DEPENDENCY / BACKFILL_PREDECESSOR_PENDING` になります。ほかの帳簿や別の系列は独立して処理します。金額を省略した取消と別の系列操作が同じ会計日・発生時刻なら、`HELD / BACKFILL_ORDER_AMBIGUOUS` で止めます。元帳簿の履歴と根拠を確認してください。別IDの再送は他の帳簿にも届くため、保留の解決前に重ねて送らないでください。
- Worker が各原本を個別に確定します。同じ操作IDと引数で再送すると現在の集計を返します。停止後は Worker の再起動で未処理分から再開します。`pending` は初回試行前の件数です。ゼロになっても `failed`、`held`、`waiting` があれば `show` で最新試行と解決履歴を確認します。
- 会計日に有効な版と指定版が異なる原本は `FAILED / POLICY_VERSION_MISMATCH` になります。方針を確認し、対象イベントごとに有効版を明示して `retry` してください。締め済みの期間への計上は通常どおり `CLOSED_PERIOD` で保留します。
- 未処理の対象がある月以降は締められません。締め承認後に対象が増えれば、確定時に再照合します。

## 依存待ちと自動再処理

次の例では、売上より先に銀行入金と決済結果を登録します。初期化済みの検証用DBで、services 法人のサンプルを初めて登録する場合に試せます。

```sh
docker compose run --rm core types apply examples/event-types.yaml
docker compose run --rm core rules apply examples/payment-events/policy.yaml
docker compose run --rm core submit examples/payment-events/collection.jsonl
docker compose run --rm core unresolved services primary 2027-01
docker compose run --rm core submit examples/payment-events/service.jsonl
docker compose run --rm core trace services primary order:42
```

最初の取込では2件とも WAITING_DEPENDENCY になります。売上が届くと、Worker が決済、銀行入金の順に処理します。trace で各イベントの `earlier_attempts` と最新の判断を確認できます。処理中は時間を置いて再照会してください。

- 方針が消し込む目的で、消込先のキーが帳簿にそろうまで ALLOCATION_TARGET_PENDING、訂正・取消の原認識が未確定なら SERIES_ORIGIN_PENDING として待機します。Worker は該当ルールが必要とする全系列と消込先を確認します。系列操作を伴わない監査用の参照は待ちません。待機中に仕訳やキーの占有は発生せず、対象月以降の締めは止まります。入金の会計日が元の債権より早い場合や相手先が異なる場合は FAILED となります。
- Compose の worker は専用キュー `opensubledger-dependencies` で1つの Workflow を維持します。Activity は1回につき依存待ちと過去イベント取込からそれぞれ最大50件を取得し、法人ロック内で状態を再確認して1件ずつ確定します。処理対象がなければ15秒後に確認します。停止中に届いた分も再起動後にDBから取得します。開発構成では1つの Temporal 名前空間に1つの会計DBを接続してください。
- 待機試行の登録から24時間を過ぎると DEPENDENCY_TIMEOUT、会計日の適用版が変わると DEPENDENCY_POLICY_CHANGED で HELD になります。担当者が原因を確認して retry してください。両条件が重なった場合も版変更を優先し、retry には有効な方針版の明示が必要です。誤送信の場合は理由付きで却下できます。
- 締め後の遅延計上は手動で再試行します。承認後も依存先が未着の場合、retry は `late posting dependency pending` と待機理由を返し、CLOSED_PERIOD 保留と承認が残ります。Worker は自動計上しません。依存解決後に、引き続き有効な承認の操作IDと版を指定して retry してください。

## 繰延認識の予定と締め前の確認

[前受取引の例](../examples/payment-events/prepaid.jsonl)では12月に決済し、1月20日の役務提供時に10,000円を売上に振り替えます。初期化済みの新しい検証用DBで、対象イベントを送る前に予定を登録します。

```sh
docker compose run --rm core types apply examples/event-types.yaml
docker compose run --rm core rules apply examples/payment-events/policy.yaml
docker compose run --rm core schedule-deferral services primary jan-43 2027-01-20 service service:43 10000
docker compose run --rm core close-check services primary 2026-12
docker compose run --rm core close-check services primary 2027-01
docker compose run --rm core submit examples/payment-events/prepaid.jsonl
docker compose run --rm core deferrals services primary
docker compose run --rm core close-check services primary 2027-01
```

- `schedule-deferral` の引数は法人、帳簿、予定ID、予定日、認識目的、明細キー、予定額です。通貨は帳簿から決まります。同じ帳簿で同じIDと内容を再送すると現在の状態を返します。別の内容や同じ明細への二重登録、計上済みのキー、締め済みの月は拒否します。
- 予定を登録しても仕訳は作らず、認識キーを消費しません。期日になっても自動計上しません。通常のイベント取込で、同じ帳簿・目的の単一の明細キーに予定日と予定額が一致する初回認識があると `RECOGNIZED` になります。未計上は `PENDING`、会計日・認識額の相違や複数キーの一括認識は `MISMATCH` です。
- `deferrals` は将来分を含む予定、実績、登録・却下履歴を返します。予定の誤りは承認者が `dismiss-deferral services primary jan-43 reviewer1 "契約の取消を確認"` のように根拠を残して却下します。必要なら新しい予定IDで登録し直します。却下は既存仕訳を変更しません。`prior_status` は却下直前の状態です。MISMATCH を却下した場合は当時の `recognition_id` と発行元・イベントID・会計日・認識額を引き続き確認できます。PENDING の却下後に同じキーが認識されても、旧予定には実績を表示しません。
- `close-check` は申請や承認を変更しない事前照会です。対象月末以前の PENDING と MISMATCH は `blockers.DEFERRED_RECOGNITION` に出ます。上の例では12月の締めを妨げず、1月は取込まで停止します。ほかの未解決案件も理由別に `count` と `items` を返します。締め順序は `in_order`、仕訳照合と停止条件は `reconciled` で確認します。取込後は12月を締めてから1月を締めます。
- 承認後も確定時に再照合します。対象月までの予定が追加され、その後却下されて未解決件数が元に戻っていても、承認した内容と変わったため STALE になります。

## 月次締めと Temporal

CLIとWorkerは同じ版を使います。正式リリース前はDBの移行を提供しないため、スキーマが変わったら開発用DBを作り直してください（`docker compose down -v`）。締めの申請と判断には TEMPORAL_ADDRESS が必要です。

1. `close demo primary 2026-12` は受付後すぐに run_id を返します。同じ月の実行中の申請は同じRunに合流します。締め済みなら新しいレビューは作りません。確定状況は balances の closed で確認できます。
2. 準備（`osl_prepare_close`）と確定（`osl_confirm_close`）は DB 関数で行い、どちらも当月の貸借合計と、判断時に固定した期待仕訳を検証します。順序・ルールID・認識目的・対象キー・全明細（科目、借貸、金額、取引先、配賦等）を照合し、欠落・余分・内容差があれば確定しません。同じ検査はコミット時にもDBで行います。NO_POSTING_REQUIRED の期待仕訳は空です。対象月以前の未解決の保留・失敗があれば締めを止めます。未消込残高は繰越可能です。
3. 返されたIDで `docker compose run --rm core review RUN_ID` を実行します。準備中は取得できません。判断件数は月末までの累計、金額は当月分です。journal と balances で明細を確認します。`digest` は承認の対象全体（月末までの判断と期待仕訳、月末残高と未消込明細、当月の保留・失敗とその試行、有効な方針の版、照合結果、仕訳CSVとその出力仕様の版）のハッシュです。
4. `docker compose run --rm core approve RUN_ID reviewer1` で承認、または `docker compose run --rm core reject RUN_ID reviewer1` で差し戻します。承認は osl_approver の接続で `osl_decide_close` を呼び、レビューのダイジェストとともに記録します。osl_app からは承認を作れません。承認者IDは自己申告で、接続したロール（`decided_by`）も記録します。同じ判断の再実行は記録を増やさず、異なる判断は拒否します。
5. 承認を記録した後で Workflow にシグナルを送ります。Worker は `osl_confirm_close` で、帳簿をロックしてダイジェストを再計算し、承認したダイジェストと一致するときだけ期間ロック・スナップショット・仕訳CSV・結果を同時に保存します（CLOSED）。違えば STALE、差し戻しなら REJECTED を記録します。結果は Run ごとに一度だけ記録し、再呼び出しは同じ結果を返します。STALE と REJECTED は未確定で終了するので、内容を確認して再申請します。シグナルが届かなくても、Workflow は15分ごとに承認記録を確かめて確定に進みます。

レビューの `expires_at` は Workflow 開始から7日後です。Worker の起動待ちも含みます。期限を過ぎると新規の承認・差し戻しはできません。判断のない申請は EXPIRED と表示されます。Worker は再申請がなくても期限切れの申請を検出し、期限内に承認されたものは再照合して CLOSED または STALE、差し戻されたものは REJECTED、判断のないものは EXPIRED と記録します。同じ月を再申請したときも先に前回の結果を確定し、承認は引き継ぎません。実行状態は [Temporal UI](http://127.0.0.1:8233/) でも確認できます。

- UI のポートは OSL_TEMPORAL_UI_PORT で変更できます。Temporal の gRPC は Compose 内部だけで公開します。開発サーバーは認証なしのため本番利用不可です。
- `docker compose build app` の後に `scripts/test-temporal.sh` で、別の一時環境を使い、Worker 停止時の受付、Temporal 再起動、復旧後の件数を検証できます。

## 設定契約

- entity と book ごとに科目表、認識方式、ルール全体をまとめて版管理します。version は正整数、effectiveFrom は適用初日の YYYY-MM-DD です。timezone（IANA名）と currency は帳簿ごとに固定で、変更できません。同一版の同一設定は再登録可能です。変更には版と適用初日の両方を進めます。判断済み（COMPLETED）の日付や締め月に遡及する版は拒否します。FAILED や HELD は版の登録を妨げません。
- accounts は一意な code、表示名 name、種別 type（asset / liability / equity / revenue / expense）を持ちます。数字だけのコードは引用符で囲みます。
- recognition は認識目的ごとの重複防止方式です。purpose は会計上の不変の識別子、name は変更できる表示名です。一度使った purpose は後の版から削除できず、`status: retired` で廃止します。廃止した目的は復活できず、ルールの対象にもできません。ある目的がこの版で新たに扱うイベント種別を、同じ namespace の他の目的（過去の版や廃止済みを含む）が扱っていると、同じ対象を二重に認識しうるため登録を止めます。新しい目的だけでなく、既存の目的にルールを足す場合も対象です。内容を確認したうえで `rules apply POLICY.yaml --acknowledge 目的` と指定すると登録でき、確認した重複は版と一緒に記録されます。この警告は設定変更時の安全策で、namespace や識別子が異なる二重計上までは検出しません。`coverage: item` はイベントの `coverage.items`（発行元をまたいで共有する明細キー）を、`coverage: scope` は `dimensions` の全値と `source_period` の月を登録します。登録後に方式・名前空間・次元は変更できません。
- rules は id、event、purpose、任意の conditions、outcome、postings を持ちます。条件は attributes の文字列の完全一致です。同じ event と purpose に対する条件の重複は登録できません。`outcome: NO_POSTING_REQUIRED` は reason が必須で postings を持てません。
- 消し込む明細には `item: settle` と `settles` を書きます。`settles` は、どの認識目的の未消込項目を消し込むかの一覧です。イベントは「どの対象への入金か」だけを持ち、認識目的は送りません。たとえば売掛金が配送の売上と請求の売上から生じるなら `settles: [sales, invoiced_sales]` とします。指定した目的に、同じ科目の未消込項目が1件だけ見つかれば消し込みます。同じ対象に2件以上あると、推測せずに FAILED とします。その場合は、目的を分けるか、科目を分けてください。廃止した目的も指定できます。訂正・取消のルールでは、そのルールの purpose だけを指定します。
- イベントに消込先（`settlements`）があるのに、この帳簿では消し込まない場合は、該当するルールに `allocations: ignore` と書きます。たとえば、毎月の役務提供で前受金を取り崩す帳簿と、請求時に全額を売上にした帳簿を並行するときに、後者で使います。`NO_POSTING_REQUIRED` のルールにも、消込明細のない仕訳を作るルールにも指定できます。消込先の到着も待ちません。指定がなければ、消込先を黙って捨てないように FAILED とします。複数のルールが当てはまり、どれも消し込まない場合は、すべてに指定が必要です。`item: settle` の明細があるルールには指定できません。

  ```yaml
  - id: month
    event: subscription.month_earned
    purpose: service
    outcome: NO_POSTING_REQUIRED
    reason: 請求時に売上を認識済み
    allocations: ignore
  ```
- postings の amount はイベントの amounts の名前、party はイベントの parties の役割です。計算式や任意コードは実行しません。金額は帳簿通貨の精度で正の値に限ります。
- 会計日は `occurredAt` を帳簿の timezone に変換した日付です。日時の小数秒は6桁（マイクロ秒）までです。DB が保存できる精度を超えると丸めで日付が変わりうるため、7桁以上は受け付けません。その日に有効な最も新しい版を選びます。法人内で、その版がイベント種別を扱う帳簿だけが判断します。扱う帳簿がなければ受付を拒否します。該当ルールなし・参照金額不足・貸借不一致・必要な対象範囲の欠落は登録しません。
- 受信キーは法人・source・eventId です。再送には保存済みの結果を返し、登録済みのキーで内容が変わった場合は隔離して拒否します。内容は[正規化した形](adr/0011-event-contract.md)で比べるため、空の項目の有無、項目や一覧の順序、日時のオフセット、金額の末尾のゼロの違いは同じ内容として扱います。

## 処理状態と保留

`submit` は帳簿ごとに `status` を返します。正常終了時も各帳簿の結果を確認してください。

| status | 意味 |
|---|---|
| COMPLETED | 判断済み。`decision.outcome` が RECOGNIZE（認識と仕訳あり）か NO_POSTING_REQUIRED（理由付きで仕訳なし） |
| HELD | 人の確認が必要。`hold.reason` が CLOSED_PERIOD（最新の締め月以前に発生）か COVERAGE_CONFLICT（同じ目的・対象キーが認識済み。`conflicts` に既存の認識元） |
| WAITING_DEPENDENCY | 消込先または訂正・取消の原イベントが未着。Worker が再処理する |
| FAILED | その帳簿の方針・マスタ・DB の検査で判断を記録できなかった。`failure` に段階（evaluate・record）と理由、`policy_version` に試した版。他の帳簿の結果は確定する |

保留と失敗は判断を作らず、対象キーも消費しません。部分重複でもイベント全体を保留します。契約違反など全帳簿に共通の誤りがあるイベントは拒否し、何も保存しません。同じ入力の他のイベントには影響しません。`held ENTITY BOOK YYYY-MM` は帳簿の会計日で絞り、保留・待機・失敗のイベント、受信日時、理由を返します。解決済みの履歴も含みます。

失敗の原因（方針・取引先マスタ・消込先の未着など）を直したら、`retry ENTITY BOOK SOURCE EVENT_ID OPERATION_ID [POLICY_VERSION]` でその帳簿だけを再処理します。

- 処理記録は試行番号付きで追記され、`show` の `earlier_attempts` に過去の試行が残ります。
- 操作の入力は OPERATION_ID・帳簿・イベント・POLICY_VERSION の組です。同じ入力の再実行は、その操作が作った試行を記録どおりに返します（`replayed: true`）。後から別の再試行で状態が進んでいても変わりません。最新の状態は `show` で確認します。
- 同じ OPERATION_ID で入力が違う要求は拒否します。拒否された要求は何も記録しないので、そのIDは未使用のままです。
- 未解決の FAILED・WAITING_DEPENDENCY と、依存待ちから期限切れ・方針変更で保留された試行は再処理できます。承認済みの遅延計上は下記の操作IDと版を使います。確定済みの判断は変わりません。
- 会計日に有効な版が失敗時と異なる場合は、POLICY_VERSION にその版を指定しない限り拒否します。

帳簿の最初の方針に `firstPeriod: "2027-01"` を指定すると、取引がなくても2027年1月から締めます。最初の方針の有効月以降を指定し、後続版でも同じ値を使います。開始前の月には計上できず、方針の適用対象となる遅着は CLOSED_PERIOD で保留します。開始前の月に締め記録やスナップショットは作りません。省略時は、初回の指定月より前に判断があると締められません。初回確定後は取引のない月も含め、翌月から順に締めます。

## 取引先マスタ

`core parties apply examples/open-items/parties.yaml` で法人内の全帳簿が共有する取引先を登録します。同一内容の再登録は可能です。役割と参照先は追加でき、ファイルから項目を消しても登録は残ります。名称の変更、コードの付け替え、同じ法人・接続先・役割でのコード重複はファイル全体を拒否します。先頭にゼロがあるコードは引用符で囲んでください。

[必須設定の例](../examples/open-items/strict.yaml)では、科目の counterparty.required が true のとき、仕訳行の party が指す役割に登録済みIDが必要です。role があればマスタ上のその役割も必要です。openItemManagement が true なら open または settle も必須です。プレビューは形式と役割を確認し、DBへの登録時にマスタと照合します。

`core party-balances example operations 2027-01` は未消込項目を取引先・科目・貸借別に集計します。締め後は確定済みの明細から集計し、取引先名は照会時のマスタ、科目名は月末時点の定義を参照します。取引先名が未登録でもIDと残高を表示します。明細管理対象外の仕訳は集計に含めません。

`core party-code example buyer:1 customer erp-demo` は顧客コードを返します。同じ会社の仕入先コードは supplier を指定します。実際のERPへの転記、統制勘定の設定、外部コードからのイベント自動変換は未実装です。

## 現段階の境界

単一DBの開発用CLIです。ルール登録は即時適用で、承認者の本人確認・職務分掌・テナント隔離は未実装です。DBのロールは osl_owner・osl_app・osl_approver に分かれ、osl_app は会計表への INSERT と締めの準備・確定関数の実行だけができます。スーパーユーザーはすべてを迂回できるため、締めの再照合は残しています。法人ロックを取る書き込み（受付、方針の登録、再試行、配賦、締めの準備・承認・確定）は READ COMMITTED のトランザクションで行う必要があり、それ以外の分離レベルは DB が拒否します。CLI と Worker は書き込みのトランザクションで READ COMMITTED を指定するので、DB やログインロールの既定の分離レベルには依存しません。方針の版の単調増加と、判断済み・締め済みの期間に版を追加しないことは、直接SQLで登録しても DB が検査します。入力は受信したバイト列とハッシュ、正規化済み内容を保存します。再評価は現在の評価器で行い、評価器の版が異なる判断は再現不可として報告します。

汎用コアは旧配送デモの logistics_closes、消込処理、CSV、閲覧画面とは独立しています。同じ取引の両方の結果を合算しないでください。
