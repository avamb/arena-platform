package staticanalysis

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var terminalUpdate = regexp.MustCompile(`(?is)\bUPDATE\s+(checkout_sessions|orders|reservations)(?:\s+(?:AS\s+)?\w+)?\s+SET\s+(.*?)(?:\bWHERE\b|\bRETURNING\b|;|$)`)
var terminalValue = regexp.MustCompile(`(?i)(?:^|,)\s*(state|status)\s*=\s*(\$\d+|CASE\b|'(?:expired|cancelled|abandoned|completed|converted|paid|refunded)')`)
var sqlName = regexp.MustCompile(`(?m)^-- name: (\w+)`)

// Each SQL primitive is checked at its Go call sites, where the transaction
// also owns the ticket and reservation writes. The argument index is used
// for primitives that can update both terminal and non-terminal states.
var terminalQueries = map[string]int{
	"AbandonCheckoutSession": -1, "ExpireCheckoutSession": -1,
	"ExpireOrderIfStillPending": -1,
	"CompleteCheckoutSession":   -1, "CompleteFreeCheckoutSession": -1,
	"UpdateOrderStatus": 3, "UpdateReservationStateGuarded": 3, "UpdateReservationState": 2,
}

func TestStaticTerminalCheckoutWrites(t *testing.T) {
	root := backendDir(t)
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			switch entry.Name() {
			case "migrations", "testdata", "tests":
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case strings.HasSuffix(path, ".sql"):
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			blocks := sqlName.FindAllSubmatchIndex(data, -1)
			for i, block := range blocks {
				end := len(data)
				if i+1 < len(blocks) {
					end = blocks[i+1][0]
				}
				name := string(data[block[2]:block[3]])
				checkTerminalSQL(t, string(data[block[1]:end]), name, path)
			}
			if len(blocks) == 0 {
				checkTerminalSQL(t, string(data), "", path)
			}
		case strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go"):
			file, err := parser.ParseFile(fset, path, nil, parser.ParseComments|parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			checkTerminalGo(t, fset, file)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func checkTerminalSQL(t *testing.T, sql, name, position string) {
	if !hasTerminalSQL(sql) {
		return
	}
	if _, ok := terminalQueries[name]; !ok {
		t.Errorf("%s: SQL terminal write %q needs a checked close or an exemption", position, name)
	}
}

func hasTerminalSQL(sql string) bool {
	for _, update := range terminalUpdate.FindAllStringSubmatch(sql, -1) {
		if terminalValue.MatchString(update[2]) {
			return true
		}
	}
	return false
}

func checkTerminalGo(t *testing.T, fset *token.FileSet, file *ast.File) {
	for _, decl := range file.Decls {
		fn, isFunc := decl.(*ast.FuncDecl)
		if !isFunc {
			ast.Inspect(decl, func(node ast.Node) bool {
				if lit, ok := node.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					sql, _ := strconv.Unquote(lit.Value)
					var name string
					if match := sqlName.FindStringSubmatch(sql); len(match) > 0 {
						name = match[1]
					}
					checkTerminalSQL(t, sql, name, fset.Position(lit.Pos()).String())
				}
				return true
			})
			continue
		}
		if fn.Body == nil {
			continue
		}
		var writes []token.Pos
		calls := make(map[string]bool)
		key := file.Name.Name + "." + fn.Name.Name
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			switch n := node.(type) {
			case *ast.CallExpr:
				name := terminalCallName(n.Fun)
				calls[name] = true
				index, primitive := terminalQueries[name]
				if (primitive && terminalCallWrites(n, index)) || terminalDelegates[name] {
					writes = append(writes, n.Pos())
				}
			case *ast.BasicLit:
				sql, err := strconv.Unquote(n.Value)
				if err == nil && hasTerminalSQL(sql) {
					writes = append(writes, n.Pos())
				}
			}
			return true
		})
		if len(writes) == 0 {
			continue
		}
		exempt := strings.Contains(fn.Doc.Text(), "не про неоплаченную покупку") || terminalNonPurchase[key] != ""
		next, delegates := terminalContinuation[key]
		if exempt || calls["CloseLinkedShopOrderTx"] || calls["CloseLinkedShopOrdersOfHoldTx"] ||
			(delegates && calls[next]) || terminalReturnsCheckoutID[key] {
			continue
		}
		for _, pos := range writes {
			t.Errorf("%s: %s terminal write needs CloseLinkedShopOrderTx in the same transaction", fset.Position(pos), key)
		}
	}
}

func terminalCallName(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		if recv, ok := f.X.(*ast.Ident); ok {
			if recv.Name == "ordering" && (f.Sel.Name == "Cancel" || f.Sel.Name == "Expire") ||
				recv.Name == "hcheckout" && f.Sel.Name == "ReleaseHold" {
				return recv.Name + "." + f.Sel.Name
			}
		}
		return f.Sel.Name
	}
	return ""
}

func terminalCallWrites(call *ast.CallExpr, index int) bool {
	if index < 0 {
		return true
	}
	if index >= len(call.Args) {
		return false
	}
	arg := call.Args[index]
	if lit, ok := arg.(*ast.BasicLit); ok {
		return lit.Value != `"active"` && lit.Value != `"manual_review"`
	}
	return true // dynamic state: require the caller's close or documented reason
}

var terminalDelegates = map[string]bool{
	"ordering.Cancel": true, "ordering.Expire": true,
	"ExpireIfStillPending": true, "releaseHoldTx": true, "orderWriteAggregate": true,
}

// Check the delegation next to each primitive or at the end of the outer
// transaction. Changes to a delegating call require updating this mapping.
var terminalContinuation = map[string]string{
	"holdclose.releaseOnce": "ExpireHoldForOrderTx",
	"hbil24.payLocked":      "ExpireHoldForOrderTx",
	// These cancel the ticket order first. ReleaseHold closes the linked
	// shop order in the reservation transaction, after releasing tickets.
	"hbil24.handleBil24CancelWired": "releaseCancelledOrderHold",
	"hbil24.payCancelOrder":         "releaseCancelledOrderHold",
	"horders.HandleCancel":          "hcheckout.ReleaseHold",
	// An operator confirms the payment: the goods order is paid, not closed.
	"hcheckout.completeReviewedCartTx": "applyLinkedShopTx",
}

// The helper returns the retired checkout ID. Its caller is checked through
// terminalDelegates, so the product close follows the final ticket write.
var terminalReturnsCheckoutID = map[string]bool{
	"hbil24.orderWriteAggregate": true,
}

var terminalNonPurchase = map[string]string{
	"hcheckout.HandleCompleteCheckout": "покупка завершена оплатой или бесплатно",
	"hcheckout.CompleteFreeCheckoutTx": "бесплатная выдача",
	"hcheckout.ConvertReservationInTx": "конвертация в билеты",
	"hcheckout.applyPlanTx":            "подтверждение платежа",
	"hcheckout.reholdForLatePaymentTx": "завершение по принятому платежу",
	"hcheckout.completeOnLiveHoldTx":   "завершение по принятому платежу (succeeded): оплаченные им товары той же транзакцией проводит applyLinkedShopTx, а товары, закрытые раньше и в платёж не вошедшие, остаются закрытыми",
	"hcheckout.closeLiveHoldTx":        "платёж уже succeeded и держит товары, закрытие ничего бы не закрыло: ещё удержанные товары той же транзакцией возвращает refundLateLinkedOrderTx или оставляет оператору applyLinkedShopTx, а закрытые раньше и в платёж не вошедшие уже на полке",
	"hcheckout.issueReviewedTicketsTx": "подтверждение платежа, корзина без товаров",
	"hcheckout.expireProviderSession":  "закрытие страницы провайдера",
	"hcheckout.releaseHoldIfNotKept":   "внутренний шаг CancelUnpaidCheckoutTx",
	"hcheckout.settleDateGoneTx":       "платёж уже succeeded (сеанс отменён): оплаченные им товары той же транзакцией проводит applyLinkedShopTx",
	"hcheckout.releaseHoldTx":          "низкоуровневая запись, места вызова проверяются",
	"httpserver.ExpireHostedPage":      "закрытие страницы провайдера",
	"hbilling.closeStripePayment":      "закрытие страницы оплаты счёта",
	"main.runCancelOrderOp":            "оплата синтетической записи для e2e",
	"ordering.ParkForManualReview":     "проверка платежа, остаток сохраняется",
	"ordering.MarkPaid":                "подтверждение платежа",
	"ordering.MarkPaidAfterSupersede":  "подтверждение платежа",
	"ordering.Cancel":                  "низкоуровневая запись, места вызова проверяются",
	"ordering.Expire":                  "низкоуровневая запись, места вызова проверяются",
	"ordering.ExpireIfStillPending":    "низкоуровневая запись, места вызова проверяются",
	"htickets.ExternalRefundOrder":     "возврат состоявшейся оплаты",
	"htickets.projectRefundOntoOrder":  "возврат состоявшейся оплаты",
	"htickets.reopenOrderTx":           "возврат не состоялся, заказ снова оплачен",
	"refunds.ProjectOrderTx":           "возврат состоявшейся оплаты",
	"hbil24.payExecuteLocked":          "подтверждение платежа",
}
