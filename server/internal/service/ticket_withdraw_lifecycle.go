package service

import (
	"fmt"
	"time"

	"gorm.io/gorm"

	"ylink-backend/internal/model"
	"ylink-backend/internal/pkg/errs"
	"ylink-backend/internal/pkg/sanitize"
	"ylink-backend/internal/repo"
)

// 提现工单生命周期深 Module：提交、审核、关闭的不变式唯一拥有者。
// 提交即扣佣（同事务行锁防双花），提现工单不可由用户关闭或重开，
// 仅可由管理端经 pay/reject 审核闭环；审计目标保持单个用户 ID。

// guardUserCloseWithdraw 用户关闭前不变式：提现工单不可由用户关闭。
// 其生命周期由管理员 pay/reject 审核闭环（提交即扣减佣金），用户关闭后
// 管理端审核入口被禁用，佣金将长期停留在已扣减状态。
func guardUserCloseWithdraw(t *model.Ticket) error {
	if t.Type == model.TicketTypeWithdraw {
		return errs.ErrTicketWithdrawClose
	}
	return nil
}

// guardUserReopenWithdraw 用户重开前不变式：提现工单同样不可重开。
// 审核完成（pay/reject）后资金闭环，重开只会误导管理端。
func guardUserReopenWithdraw(t *model.Ticket) error {
	if t.Type == model.TicketTypeWithdraw {
		return errs.ErrTicketWithdrawClose
	}
	return nil
}

// guardAdminCloseWithdraw 管理端直接關单前不变式：提现工单必须走 pay/reject
// 审核闭环，直接關单会绕过打款/退回记账，被扣佣金无处可去。
func guardAdminCloseWithdraw(t *model.Ticket) error {
	if t.Type == model.TicketTypeWithdraw {
		return errs.ErrTicketWithdrawClose
	}
	return nil
}

// withdrawInfo 提现工单附带的结构化提现信息唯一读 seam：
// 非提现工单返回 nil，查询失败降级为 nil 不阻断详情。
func withdrawInfo(db *gorm.DB, repos *repo.Repos, t *model.Ticket) *model.TicketWithdrawInfo {
	if t.Type != model.TicketTypeWithdraw {
		return nil
	}
	w, err := repos.Withdraw.GetByTicketID(db, t.ID)
	if err != nil {
		return nil
	}
	return &model.TicketWithdrawInfo{
		ID: w.ID, UserID: w.UserID, Amount: model.FenToYuan(w.Amount),
		Method: w.Method, Account: w.Account, Status: w.Status,
		ReviewRemark: w.ReviewRemark, ReviewedAt: w.ReviewedAt, CreatedAt: w.CreatedAt,
	}
}

// submitWithdrawTx 生命周期·提交：行锁查用户 → 代理身份 → 余额 → 提交即扣减 →
// 四写（工单/首条结构化消息/提现单/提现流水）。调用方须先经 money 深 Module
// checked 金额（非法金额在此即不可表达），本函数内不再二次解析元。
func submitWithdrawTx(tx *gorm.DB, repos *repo.Repos, userID, amountFen int64, method, account string) (*model.WithdrawItem, error) {
	user, err := repos.User.GetByIDForUpdate(tx, userID)
	if err != nil {
		return nil, errs.ErrNotFound
	}
	if user.Role != model.RoleAgent {
		return nil, errs.ErrWithdrawForbidden
	}
	if user.CommissionBalance < amountFen {
		return nil, errs.ErrCommissionInsufficient
	}
	// 提交即扣减：重复提交相同金额受余额拦截（防双花）
	user.CommissionBalance -= amountFen
	if err := repos.User.Save(tx, user); err != nil {
		return nil, err
	}
	now := time.Now()
	ticket := &model.Ticket{
		UserID: userID, Subject: "佣金提现申请", Level: 0, Type: model.TicketTypeWithdraw,
		Status: model.TicketStatusOpen, LastReplyAt: &now,
	}
	if err := repos.Ticket.Create(tx, ticket); err != nil {
		return nil, err
	}
	method = sanitize.Text(method)
	account = sanitize.Text(account)
	msg := fmt.Sprintf("【佣金提现申请】\n提现方式：%s\n收款账号：%s\n金额：%.2f 元",
		method, account, model.FenToYuan(amountFen))
	if err := repos.Ticket.CreateMessage(tx, &model.TicketMessage{
		TicketID: ticket.ID, SenderType: model.TicketSenderUser, SenderID: userID, Message: msg,
	}); err != nil {
		return nil, err
	}
	w := &model.CommissionWithdraw{
		UserID: userID, TicketID: ticket.ID, Amount: amountFen,
		Method: method, Account: account, Status: model.WithdrawPending,
	}
	if err := repos.Withdraw.Create(tx, w); err != nil {
		return nil, err
	}
	// 提现流水入账（order_no='w<提现单ID>'；仅 biz_type=0 受订单号唯一约束）
	if err := repos.Commission.Create(tx, &model.CommissionLog{
		InviteUserID: userID, FromUserID: userID,
		OrderNo: fmt.Sprintf("w%d", w.ID), Amount: amountFen,
		BizType: model.CommissionBizWithdraw, Status: model.WithdrawPending,
	}); err != nil {
		return nil, err
	}
	return toWithdrawItem(w), nil
}

// withdrawReviewOut 生命周期·审核的域输出：调用方（admin）据此写审计，
// 目标保持单个用户 ID（提现不混用批量摘要 batch:<count>）。
type withdrawReviewOut struct {
	action     string // withdraw_pay / withdraw_reject
	userID     int64
	withdrawID int64
	amountFen  int64
	method     string
}

// reviewWithdrawTx 生命周期·审核：取工单 → 取提现单（行锁）→ pay 确认打款 /
// reject 自动退回佣金（提交时已扣减，拒绝必须原路退回防资损）→ 流水同步三态 →
// 关单 + 系统消息留痕（DB 操作顺序需与提现审核测试 sqlmock 期望保持一致）。
func reviewWithdrawTx(tx *gorm.DB, repos *repo.Repos, ticketID, adminID int64, approve bool, remark string) (*withdrawReviewOut, error) {
	ticket, err := repos.Ticket.GetByID(tx, ticketID)
	if err != nil {
		return nil, errs.ErrNotFound
	}
	if ticket.Type != model.TicketTypeWithdraw {
		return nil, errs.ErrConflict
	}
	w, err := repos.Withdraw.GetByTicketIDForUpdate(tx, ticketID)
	if err != nil {
		return nil, errs.ErrNotFound
	}
	if w.Status != model.WithdrawPending {
		return nil, errs.ErrWithdrawStatus
	}
	now := time.Now()
	action := "withdraw_reject"
	var sysMsg string
	if approve {
		w.Status = model.WithdrawPaid
		sysMsg = "管理员已确认打款，佣金提现完成。"
		action = "withdraw_pay"
	} else {
		// 拒绝：自动退回佣金（提交时已扣减，拒绝必须原路退回防资损）
		user, err := repos.User.GetByIDForUpdate(tx, w.UserID)
		if err != nil {
			return nil, err
		}
		user.CommissionBalance += w.Amount
		if err := repos.User.Save(tx, user); err != nil {
			return nil, err
		}
		w.Status = model.WithdrawRefunded
		sysMsg = "管理员已拒绝该提现申请，佣金已退回账户。"
	}
	if remark != "" {
		r := sanitize.Text(remark)
		w.ReviewRemark = &r
		sysMsg += "备注：" + r
	}
	w.ReviewedAt = &now
	if err := repos.Withdraw.Save(tx, w); err != nil {
		return nil, err
	}
	// 提现流水同步三态（biz_type=1 行 status 0→1/2）
	if err := repos.Commission.MarkWithdrawLogStatus(tx, w.ID, w.Status, now); err != nil {
		return nil, err
	}
	// 关闭工单 + 系统消息留痕
	if err := repos.Ticket.CreateMessage(tx, &model.TicketMessage{
		TicketID: ticketID, SenderType: model.TicketSenderAdmin, SenderID: adminID, Message: sysMsg,
	}); err != nil {
		return nil, err
	}
	if err := repos.Ticket.UpdateStatus(tx, ticketID, model.TicketStatusClosed); err != nil {
		return nil, err
	}
	return &withdrawReviewOut{
		action: action, userID: w.UserID, withdrawID: w.ID,
		amountFen: w.Amount, method: w.Method,
	}, nil
}
