package library

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/asynccnu/ccnubox-be/bff/errs"
	"github.com/asynccnu/ccnubox-be/bff/pkg/ginx"
	"github.com/asynccnu/ccnubox-be/bff/web"
	"github.com/asynccnu/ccnubox-be/bff/web/ijwt"
	libraryv1 "github.com/asynccnu/ccnubox-be/common/api/gen/proto/library/v1"
	commontool "github.com/asynccnu/ccnubox-be/common/tool"
	"github.com/gin-gonic/gin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var errInvitationRejected = errors.New("invitation request rejected")

type LibraryHandler struct {
	LibraryClient  libraryv1.LibraryServiceClient // 注入 grpc 服务
	Administrators map[string]struct{}
}

func NewLibraryHandler(client libraryv1.LibraryServiceClient, admins map[string]struct{}) *LibraryHandler {
	return &LibraryHandler{
		LibraryClient:  client,
		Administrators: admins,
	}
}

func (h *LibraryHandler) RegisterRoutes(s *gin.RouterGroup, authMiddleware gin.HandlerFunc) {
	sg := s.Group("/library")
	sg.POST("/notify_team_invitation", authMiddleware, ginx.WrapClaims(h.NotifyTeamInvitation))
	sg.POST("/get_seat", authMiddleware, ginx.WrapClaimsAndReq(h.GetSeatInfos))
	sg.POST("/reserve_seat", authMiddleware, ginx.WrapClaimsAndReq(h.ReserveSeat))
	sg.POST("/get_seat_records", authMiddleware, ginx.WrapClaimsAndReq(h.GetSeatRecord))
	sg.POST("/get_discussion", authMiddleware, ginx.WrapClaimsAndReq(h.GetDiscussion))
	sg.POST("/cancel_reserve", authMiddleware, ginx.WrapClaimsAndReq(h.CancelReserve))
	sg.POST("/create_comment", authMiddleware, ginx.WrapClaimsAndReq(h.CreateComment))
	sg.GET("/get_comments", authMiddleware, ginx.WrapClaimsAndReq(h.GetComments))
	sg.GET("/delete_comment", authMiddleware, ginx.WrapClaimsAndReq(h.DeleteComment))
	sg.POST("/reserve_randomly", authMiddleware, ginx.WrapClaimsAndReq(h.ReserveSeatRandomly))
	sg.POST("/get_random_seat", authMiddleware, ginx.WrapClaimsAndReq(h.GetRandomSeat))
	sg.POST("/confirm_reservation", authMiddleware, ginx.WrapClaimsAndReq(h.ConfirmReservation))
	sg.POST("/get_smart_seat", authMiddleware, ginx.WrapClaimsAndReq(h.GetSmartSeatPlans))
	sg.POST("/reserve_smart_seat", authMiddleware, ginx.WrapClaimsAndReq(h.ReserveSmartSeatPlan))
	sg.POST("/cancel_smart_seat", authMiddleware, ginx.WrapClaimsAndReq(h.CancelSmartSeatPlan))
}

// GetSeatInfos 获取图书馆座位信息
// @Summary 获取图书馆座位信息
// @Description 默认获取当天图书馆座位信息
// @Tags library
// @Accept json
// @Produce json
// @Param Authorization header string true "Bearer Token"
// @Param request body GetSeatRequest true "获取座位请求"
// @Success 200 {object} web.Response{data=GetSeatResponse} "成功返回图书馆座位信息"
// @Failure 500 {object} web.Response "系统异常，获取失败"
// @Router /library/get_seat [post]
func (h *LibraryHandler) GetSeatInfos(ctx *gin.Context, req GetSeatRequest, uc ijwt.UserClaims) (web.Response, error) {
	res, err := h.LibraryClient.GetSeat(ctx, &libraryv1.GetSeatRequest{
		RoomIds: req.RoomIDs,
		StuId:   uc.StudentId,
	})
	if err != nil {
		return web.Response{}, errs.GET_SEAT_ERROR(err)
	}

	roomList := make([]Room, 0, len(res.RoomSeats))

	for _, room := range res.RoomSeats {
		seatList := make([]Seat, 0, len(room.Seats))

		for _, seat := range room.Seats {
			seatList = append(seatList, convertSeatVO(seat))
		}

		roomList = append(roomList, Room{
			RoomID: room.RoomId,
			Seats:  seatList,
		})
	}

	resp := GetSeatResponse{
		Rooms: roomList,
	}

	return web.Response{
		Msg:  "Success",
		Data: resp,
	}, nil
}

// convertSeatVO 将图书馆 proto 座位转换为前端 VO
func convertSeatVO(seat *libraryv1.Seat) Seat {
	if seat == nil {
		return Seat{}
	}
	freeList := make([]FreeTime, 0, len(seat.FreeList))
	for _, ts := range seat.FreeList {
		freeList = append(freeList, FreeTime{
			Start: ts.Start,
			End:   ts.End,
		})
	}
	return Seat{
		ID:        seat.ID,
		Label:     seat.Label,
		Name:      seat.Name,
		Status:    seat.Status,
		AfterFree: seat.AfterFree,
		FreeList:  freeList,
	}
}

// ReserveSeat 预约图书馆座位
// @Summary 预约图书馆座位
// @Description 预约图书馆座位
// @Tags library
// @Accept json
// @Produce json
// @Param Authorization header string true "Bearer Token"
// @Param request body ReserveSeatRequest true "预约座位的请求参数"
// @Success 200 {object} web.Response "成功返回预约成功"
// @Failure 500 {object} web.Response "系统异常，预约失败"
// @Router /library/reserve_seat [post]
func (h *LibraryHandler) ReserveSeat(ctx *gin.Context, req ReserveSeatRequest, uc ijwt.UserClaims) (web.Response, error) {
	msg, err := h.LibraryClient.ReserveSeat(ctx, &libraryv1.ReserveSeatRequest{
		DevId: req.DevID,
		Start: req.Start,
		End:   req.End,
		StuId: uc.StudentId,
	})
	if err != nil {
		return web.Response{}, errs.RESERVE_SEAT_ERROR(err)
	}
	resp := ReserveSeatResponse{Message: msg.Message}

	return web.Response{
		Msg: resp.Message,
	}, nil
}

// GetSeatRecord 获取预约记录
// @Summary 获取预约记录
// @Description 获取预约记录
// @Tags library
// @Accept json
// @Produce json
// @Param Authorization header string true "Bearer Token"
// @Param request body GetSeatRecordRequest true "预约座位的请求参数"
// @Success 200 {object} web.Response{data=GetSeatRecordResponse} "成功返回预约记录"
// @Failure 500 {object} web.Response "系统异常，获取失败"
// @Router /library/get_seat_records [post]
func (h *LibraryHandler) GetSeatRecord(ctx *gin.Context, req GetSeatRecordRequest, uc ijwt.UserClaims) (web.Response, error) {
	res, err := h.LibraryClient.GetSeatRecord(ctx, &libraryv1.GetSeatRecordRequest{
		StuId: uc.StudentId,
		Date:  req.Date,
	})
	if err != nil {
		return web.Response{}, errs.GET_SEAT_RECORD_ERROR(err)
	}

	respRecords := make([]Record, 0, len(res.Record))
	for _, record := range res.Record {
		respRecords = append(respRecords, Record{
			ID:        record.Id,
			StuID:     uc.StudentId,
			SeatID:    record.SeatId,
			RoomID:    record.RoomId,
			RoomName:  record.RoomName,
			BuildName: record.BuildName,
			FloorName: record.FloorName,
			SeatLabel: record.SeatLabel,
			MakeBegin: record.MakeBegin,
			MakeEnd:   record.MakeEnd,
			MakeDate:  record.MakeDate,
			Message:   record.Message,
			Status:    record.Status,
		})
	}

	resp := GetSeatRecordResponse{
		Records: respRecords,
	}

	return web.Response{
		Msg:  "Success",
		Data: resp,
	}, nil
}

// GetCreditPoint 获取信誉分
// @Summary 获取信誉分
// @Description 获取信誉分及扣分记录
// @Tags library
// @Accept json
// @Produce json
// @Param Authorization header string true "Bearer Token"
// @Success 200 {object} web.Response{data=GetCreditPointResponse} "成功返回信誉分"
// @Failure 500 {object} web.Response "系统异常，获取失败"
// TODO：不可用
func (h *LibraryHandler) GetCreditPoint(ctx *gin.Context, uc ijwt.UserClaims) (web.Response, error) {
	res, err := h.LibraryClient.GetCreditPoint(ctx, &libraryv1.GetCreditPointRequest{
		StuId: uc.StudentId,
	})
	if err != nil {
		return web.Response{}, errs.GET_CREDIT_POINTS_ERROR(err)
	}

	summary := CreditSummary{
		System: res.CreditSummary.System,
		Remain: res.CreditSummary.Remain,
		Total:  res.CreditSummary.Total,
	}

	records := make([]CreditRecord, 0, len(res.CreditRecord))
	for _, record := range res.CreditRecord {
		records = append(records, CreditRecord{
			Title:    record.Title,
			Subtitle: record.Subtitle,
			Location: record.Location,
		})
	}

	resp := GetCreditPointResponse{
		CreditPoints: CreditPoints{
			Summary: summary,
			Records: records,
		},
	}

	return web.Response{
		Msg:  "Success",
		Data: resp,
	}, nil
}

// GetDiscussion 获取图书馆研讨间信息
// @Summary 获取图书馆研讨间信息
// @Description 传入时间获取图书馆研讨间信息
// @Tags library
// @Accept json
// @Produce json
// @Param Authorization header string true "Bearer Token"
// @Param request body GetDiscussionRequest true "获取研讨间信息的请求参数"
// @Success 200 {object} web.Response{data=GetDiscussionResponse} "成功返回图书馆研讨间信息"
// @Failure 500 {object} web.Response "系统异常，获取失败"
// @Router /library/get_discussion [post]
func (h *LibraryHandler) GetDiscussion(ctx *gin.Context, req GetDiscussionRequest, uc ijwt.UserClaims) (web.Response, error) {
	res, err := h.LibraryClient.GetDiscussion(ctx, &libraryv1.GetDiscussionRequest{
		RoomType: req.RoomTypeID,
		VenueId:  req.VenueID,
		Date:     req.Date,
		StuId:    uc.StudentId,
	})
	if err != nil {
		return web.Response{}, errs.GET_DISCUSSION_ERROR(err)
	}

	discussions := make([]Discussion, 0, len(res.Discussions))
	for _, d := range res.Discussions {
		ts := make([]DisableTime, 0, len(d.DisableList))
		for _, t := range d.DisableList {
			ts = append(ts, DisableTime{
				Start: t.Start,
				End:   t.End,
			})
		}
		discussions = append(discussions, Discussion{
			RoomID:      d.RoomId,
			RoomType:    d.RoomType,
			Name:        d.Name,
			VenueID:     d.VenueId,
			Address:     d.Address,
			DisableList: ts,
		})
	}

	resp := GetDiscussionResponse{
		Discussions: discussions,
	}

	return web.Response{
		Msg:  "Success",
		Data: resp,
	}, nil
}

// SearchUser 搜索学生ID
// @Summary 搜索学生ID
// @Description 传入学生学号获取对应的学生ID
// @Tags library
// @Accept json
// @Produce json
// @Param Authorization header string true "Bearer Token"
// @Param request query SearchUserRequest true "搜索学生ID的请求参数"
// @Success 200 {object} web.Response{data=SearchUserResponse} "成功返回学生的ID"
// @Failure 500 {object} web.Response "系统异常，获取失败"
// TODO：不可用，要删
func (h *LibraryHandler) SearchUser(ctx *gin.Context, req SearchUserRequest, uc ijwt.UserClaims) (web.Response, error) {
	res, err := h.LibraryClient.SearchUser(ctx, &libraryv1.SearchUserRequest{
		StudentId: req.StudentID,
		StuId:     uc.StudentId,
	})
	if err != nil {
		return web.Response{}, errs.SEARCH_USER_ERROR(err)
	}

	resp := SearchUserResponse{
		Search: Search{
			ID:    res.Id,
			Pid:   res.Pid,
			Name:  res.Name,
			Label: res.Label,
		},
	}

	return web.Response{
		Msg:  "Success",
		Data: resp,
	}, nil
}

// ReserveDiscussion 预约研讨间
// @Summary 预约研讨间
// @Description 传入学生ID,时间,主题等预约研讨间
// @Tags library
// @Accept json
// @Produce json
// @Param Authorization header string true "Bearer Token"
// @Param request body ReserveDiscussionRequest true "预约研讨间所需要的参数"
// @Success 200 {object} web.Response "成功返回预约研讨间成功"
// @Failure 500 {object} web.Response "系统异常，获取失败"
// TODO：不可用
func (h *LibraryHandler) ReserveDiscussion(ctx *gin.Context, req ReserveDiscussionRequest, uc ijwt.UserClaims) (web.Response, error) {
	_, err := h.LibraryClient.ReserveDiscussion(ctx, &libraryv1.ReserveDiscussionRequest{
		DevId:  req.DevID,
		LabId:  req.LabID,
		KindId: req.KindID,
		Title:  req.Title,
		Start:  req.Start,
		End:    req.End,
		List:   req.List,
		StuId:  uc.StudentId,
	})
	if err != nil {
		return web.Response{}, errs.RESERVE_DISCUSSION_ERROR(err)
	}

	return web.Response{
		Msg: "Success",
	}, nil
}

// CancelReserve 取消预约
// @Summary 取消预约
// @Description 取消预约
// @Tags library
// @Accept json
// @Produce json
// @Param Authorization header string true "Bearer Token"
// @Param request query CancelReserveRequest true "取消预约所需要的参数"
// @Success 200 {object} web.Response "成功返回取消预约成功"
// @Failure 500 {object} web.Response "系统异常，获取失败"
// @Router /library/cancel_reserve [post]
func (h *LibraryHandler) CancelReserve(ctx *gin.Context, req CancelReserveRequest, uc ijwt.UserClaims) (web.Response, error) {
	resp, err := h.LibraryClient.CancelReserve(ctx, &libraryv1.CancelReserveRequest{
		Id:    req.ID,
		StuId: uc.StudentId,
	})
	if err != nil {
		return web.Response{}, errs.CANCEL_SEAT_ERROR(err)
	}

	return web.Response{
		Msg: resp.Message,
	}, nil
}

// CreateComment 创建评论
// @Summary 创建评论
// @Description 创建座位评论
// @Tags library
// @Accept json
// @Produce json
// @Param Authorization header string true "Bearer Token"
// @Param request body CreateCommentReq true "评论参数"
// @Success 200 {object} web.Response "成功返回创建信息"
// @Failure 500 {object} web.Response "系统异常，创建失败"
// @Router /library/create_comment [post]
func (h *LibraryHandler) CreateComment(ctx *gin.Context, req CreateCommentReq, uc ijwt.UserClaims) (web.Response, error) {
	// 不知道用户名到底要不要实现，这里直接用学号代替了先
	msg, err := h.LibraryClient.CreateComment(ctx, &libraryv1.CreateCommentReq{
		SeatId:   req.SeatID,
		Content:  req.Content,
		Rating:   int64(req.Rating),
		Username: uc.StudentId,
	})
	if err != nil {
		return web.Response{}, errs.CREATE_COMMENT_ERROR(err)
	}

	return web.Response{
		Msg: msg.Message,
	}, nil
}

// GetComments 获取评论
// @Summary 获取评论
// @Description 获取某个座位的评论列表
// @Tags library
// @Accept json
// @Produce json
// @Param Authorization header string true "Bearer Token"
// @Param id query int true "座位 ID (devID)"
// @Success 200 {object} web.Response{data=[]Comment} "成功返回评论列表"
// @Failure 500 {object} web.Response "系统异常，获取失败"
// @Router /library/get_comments [get]
func (h *LibraryHandler) GetComments(ctx *gin.Context, req IDreq, uc ijwt.UserClaims) (web.Response, error) {
	comments, err := h.LibraryClient.GetComments(ctx, &libraryv1.ID{Id: int64(req.ID)})
	if err != nil {
		return web.Response{}, errs.GET_COMMENT_ERROR(err)
	}

	return web.Response{
		Msg:  "Success",
		Data: comments.Comment,
	}, nil
}

// DeleteComment 删除评论
// @Summary 删除评论
// @Description 通过评论 ID 删除本人评论
// @Tags library
// @Accept json
// @Produce json
// @Param Authorization header string true "Bearer Token"
// @Param id query int true "评论 ID"
// @Success 200 {object} web.Response "成功返回删除信息"
// @Failure 401 {object} web.Response "身份验证失败"
// @Failure 403 {object} web.Response "无权删除该评论或评论不存在"
// @Failure 422 {object} web.Response "请求参数错误"
// @Failure 500 {object} web.Response "系统异常，删除失败"
// @Router /library/delete_comment [get]
func (h *LibraryHandler) DeleteComment(ctx *gin.Context, req IDreq, uc ijwt.UserClaims) (web.Response, error) {
	msg, err := h.LibraryClient.DeleteOwnComment(ctx, &libraryv1.DeleteCommentReq{
		Id: int64(req.ID), OperatorStudentId: uc.StudentId,
	})
	if err != nil {
		switch status.Code(err) {
		case codes.PermissionDenied:
			return web.Response{}, errs.DELETE_COMMENT_FORBIDDEN_ERROR(err)
		case codes.Unauthenticated:
			return web.Response{}, errs.UNAUTHORIZED_ERROR(err)
		case codes.InvalidArgument:
			return web.Response{}, errs.BAD_ENTITY_ERROR(err)
		default:
			return web.Response{}, errs.DELETE_COMMENT_ERROR(err)
		}
	}

	return web.Response{
		Msg: msg.Message,
	}, nil
}

// ReserveSeatRandomly 随机预约座位
// @Summary 随机预约座位
// @Description 全校随机选座（可指定楼层）
// @Tags library
// @Accept json
// @Produce json
// @Param Authorization header string true "Bearer Token"
// @Param request body ReserveSeatRandomlyRequest true "随机预约参数"
// @Success 200 {object} web.Response{data=ReserveSeatRandomlyResponse} "成功返回预约信息"
// @Failure 500 {object} web.Response "系统异常，预约失败"
// @Router /library/reserve_randomly [post]
func (h *LibraryHandler) ReserveSeatRandomly(ctx *gin.Context, req ReserveSeatRandomlyRequest, uc ijwt.UserClaims) (web.Response, error) {
	msg, err := h.LibraryClient.ReserveSeatRandomly(ctx, &libraryv1.ReserveSeatRandomlyRequest{
		Start:  req.Start,
		End:    req.End,
		StuId:  uc.StudentId,
		RoomId: req.RoomID,
	})
	if err != nil {
		return web.Response{}, errs.RESERVE_SEAT_ERROR(err)
	}

	return web.Response{
		Msg: msg.Message,
	}, nil
}

// NotifyTeamInvitation 提交学校已成功发出的组队邀请通知
// @Summary 提交研讨室组队邀请通知
// @Description 仅队长上报学校已邀请且待确认的成员；同队同人最多一次。受理不表示已送达，不返回收件人订阅或设备情况。默认关闭，临时失败最多自动重试三次。
// @Tags library
// @Accept json
// @Produce json
// @Param Authorization header string true "Bearer Token"
// @Param request body NotifyTeamInvitationRequest true "队伍ID为数字字符串；原始学号数组1～20项，请求体最多8KiB"
// @Success 200 {object} web.Response{data=NotifyTeamInvitationResponse} "通知请求已受理"
// @Failure 400 {object} web.Response "非法参数、未知字段、自通知或尾随JSON"
// @Failure 401 {object} web.Response "未登录或Token失效"
// @Failure 403 {object} web.Response "学校身份或队长不匹配"
// @Failure 409 {object} web.Response "队伍或邀请关系已失效"
// @Failure 413 {object} web.Response "请求体超过8KiB"
// @Failure 429 {object} web.Response "频率超限，按Retry-After退避"
// @Failure 503 {object} web.Response "功能关闭、订阅未就绪或学校依赖暂不可用"
// @Failure 500 {object} web.Response "事务失败，使用相同参数重试"
// @Router /library/notify_team_invitation [post]
func (h *LibraryHandler) NotifyTeamInvitation(ctx *gin.Context, uc ijwt.UserClaims) (web.Response, error) {
	// 只收紧本路由，不修改其他接口的宽松绑定行为。
	ctx.Request.Body = http.MaxBytesReader(ctx.Writer, ctx.Request.Body, 8<<10)
	raw, err := io.ReadAll(ctx.Request.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return web.Response{}, errs.TEAM_INVITATION_TOO_LARGE_ERROR(errInvitationRejected)
		}
		return web.Response{}, errs.TEAM_INVITATION_INVALID_ERROR(errInvitationRejected)
	}
	if !utf8.Valid(raw) {
		return web.Response{}, errs.TEAM_INVITATION_INVALID_ERROR(errInvitationRejected)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var req NotifyTeamInvitationRequest
	if err := decoder.Decode(&req); err != nil {
		return web.Response{}, errs.TEAM_INVITATION_INVALID_ERROR(errInvitationRejected)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return web.Response{}, errs.TEAM_INVITATION_INVALID_ERROR(errInvitationRejected)
	}
	// Library 再按配置检查原始数组上限，不能在这里先去重。
	if _, err := commontool.NormalizeTeamInvitation(uc.StudentId, req.TeamID, req.StudentIDs, 20); err != nil {
		return web.Response{}, errs.TEAM_INVITATION_INVALID_ERROR(errInvitationRejected)
	}
	callCtx, cancel := context.WithTimeout(ctx.Request.Context(), 20*time.Second)
	defer cancel()
	_, err = h.LibraryClient.NotifyTeamInvitation(callCtx, &libraryv1.NotifyTeamInvitationRequest{OperatorStudentId: uc.StudentId, TeamId: req.TeamID, StudentIds: req.StudentIDs})
	if err != nil {
		switch status.Code(err) {
		case codes.InvalidArgument:
			return web.Response{}, errs.TEAM_INVITATION_INVALID_ERROR(errInvitationRejected)
		case codes.PermissionDenied:
			return web.Response{}, errs.TEAM_INVITATION_FORBIDDEN_ERROR(errInvitationRejected)
		case codes.FailedPrecondition:
			return web.Response{}, errs.TEAM_INVITATION_CONFLICT_ERROR(errInvitationRejected)
		case codes.ResourceExhausted:
			ctx.Header("Retry-After", "60")
			return web.Response{}, errs.TEAM_INVITATION_LIMITED_ERROR(errInvitationRejected)
		case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled, codes.Unauthenticated:
			return web.Response{}, errs.TEAM_INVITATION_UNAVAILABLE_ERROR(errInvitationRejected)
		default:
			return web.Response{}, errs.TEAM_INVITATION_INTERNAL_ERROR(errInvitationRejected)
		}
	}
	return web.Response{Msg: "通知请求已受理，实际送达以接收方设置及设备状态为准", Data: NotifyTeamInvitationResponse{Status: "accepted"}}, nil
}

// GetRandomSeat 随机选座（返回候选座位，不直接预约）
// @Summary 随机选座（候选）
// @Description 根据房间、日期与时间段随机返回一个可用座位，不直接预约；重新随机时可通过 exclude_seat_ids 排除已出现过的座位
// @Tags library
// @Accept json
// @Produce json
// @Param Authorization header string true "Bearer Token"
// @Param request body GetRandomSeatRequest true "随机选座请求"
// @Success 200 {object} web.Response{data=GetRandomSeatResponse} "成功返回随机候选座位"
// @Failure 401 {object} web.Response "未登录"
// @Failure 422 {object} web.Response "参数错误，code=40002"
// @Failure 500 {object} web.Response "系统异常，获取失败；该时段无可用座位时 code=51515"
// @Router /library/get_random_seat [post]
func (h *LibraryHandler) GetRandomSeat(ctx *gin.Context, req GetRandomSeatRequest, uc ijwt.UserClaims) (web.Response, error) {
	res, err := h.LibraryClient.GetRandomSeat(ctx, &libraryv1.GetRandomSeatRequest{
		StuId:          uc.StudentId,
		RoomIds:        req.RoomIDs,
		Date:           req.Date,
		Start:          req.Start,
		End:            req.End,
		ExcludeSeatIds: req.ExcludeSeatIDs,
	})
	if err != nil {
		if libraryv1.IsNoAvailableSeatError(err) {
			return web.Response{}, errs.NO_AVAILABLE_SEAT_ERROR(err)
		}
		return web.Response{}, errs.GET_RANDOM_SEAT_ERROR(err)
	}

	return web.Response{
		Msg: "Success",
		Data: GetRandomSeatResponse{
			RoomID: res.RoomId,
			Seat:   convertSeatVO(res.Seat),
		},
	}, nil
}

// ConfirmReservation 确认预约座位
// @Summary 确认预约座位
// @Description 预约随机选座中确认的座位（携带指定日期与时间段）
// @Tags library
// @Accept json
// @Produce json
// @Param Authorization header string true "Bearer Token"
// @Param request body ConfirmReservationRequest true "确认预约请求"
// @Success 200 {object} web.Response "成功返回预约结果"
// @Failure 401 {object} web.Response "未登录"
// @Failure 422 {object} web.Response "参数错误，code=40002"
// @Failure 500 {object} web.Response "系统异常，预约失败"
// @Router /library/confirm_reservation [post]
func (h *LibraryHandler) ConfirmReservation(ctx *gin.Context, req ConfirmReservationRequest, uc ijwt.UserClaims) (web.Response, error) {
	msg, err := h.LibraryClient.ConfirmReservation(ctx, &libraryv1.ConfirmReservationRequest{
		StuId: uc.StudentId,
		DevId: req.DevID,
		Date:  req.Date,
		Start: req.Start,
		End:   req.End,
	})
	if err != nil {
		return web.Response{}, errs.CONFIRM_RESERVATION_ERROR(err)
	}

	return web.Response{
		Msg: msg.Message,
	}, nil
}

// GetSmartSeatPlans 智能选座方案
// @Summary 智能选座方案
// @Description 根据房间、日期与时间段生成多个座位接力方案；本接口只返回方案，不直接预约
// @Tags library
// @Accept json
// @Produce json
// @Param Authorization header string true "Bearer Token"
// @Param request body GetSmartSeatRequest true "智能选座方案请求"
// @Success 200 {object} web.Response{data=GetSmartSeatResponse} "成功返回智能选座方案（按换座次数升序）"
// @Failure 401 {object} web.Response "未登录"
// @Failure 422 {object} web.Response "参数错误，code=40002"
// @Failure 500 {object} web.Response "系统异常，获取失败；该时段无法拼出完整方案时 code=51515"
// @Router /library/get_smart_seat [post]
func (h *LibraryHandler) GetSmartSeatPlans(ctx *gin.Context, req GetSmartSeatRequest, uc ijwt.UserClaims) (web.Response, error) {
	res, err := h.LibraryClient.GetSmartSeatPlans(ctx, &libraryv1.GetSmartSeatPlansRequest{
		StuId:   uc.StudentId,
		RoomIds: req.RoomIDs,
		Date:    req.Date,
		Start:   req.Start,
		End:     req.End,
	})
	if err != nil {
		if libraryv1.IsNoAvailableSeatError(err) {
			return web.Response{}, errs.NO_AVAILABLE_SEAT_ERROR(err)
		}
		return web.Response{}, errs.GET_SMART_SEAT_ERROR(err)
	}

	plans := make([]SmartSeatPlan, 0, len(res.Plans))
	for _, plan := range res.Plans {
		segments := make([]SmartSeatSegment, 0, len(plan.Segments))
		for _, segment := range plan.Segments {
			segments = append(segments, SmartSeatSegment{
				SeatID:    segment.SeatId,
				SeatLabel: segment.SeatLabel,
				SeatName:  segment.SeatName,
				RoomID:    segment.RoomId,
				Start:     segment.Start,
				End:       segment.End,
			})
		}
		plans = append(plans, SmartSeatPlan{
			Segments:     segments,
			SegmentCount: plan.SegmentCount,
		})
	}

	return web.Response{
		Msg:  "Success",
		Data: GetSmartSeatResponse{Plans: plans},
	}, nil
}

// ReserveSmartSeatPlan 预约智能选座方案
// @Summary 预约智能选座方案
// @Description 预约选中的智能选座方案（携带全部座位分段，全部成功才算预约成功）
// @Tags library
// @Accept json
// @Produce json
// @Param Authorization header string true "Bearer Token"
// @Param request body ReserveSmartSeatRequest true "预约智能选座请求"
// @Success 200 {object} web.Response "成功返回预约结果"
// @Failure 401 {object} web.Response "未登录"
// @Failure 422 {object} web.Response "参数错误，code=40002"
// @Failure 500 {object} web.Response "系统异常，预约失败；部分座位被占用时 code=51515"
// @Router /library/reserve_smart_seat [post]
func (h *LibraryHandler) ReserveSmartSeatPlan(ctx *gin.Context, req ReserveSmartSeatRequest, uc ijwt.UserClaims) (web.Response, error) {
	segments := make([]*libraryv1.SmartSeatSegment, 0, len(req.Segments))
	for _, segment := range req.Segments {
		segments = append(segments, &libraryv1.SmartSeatSegment{
			SeatId:    segment.SeatID,
			SeatLabel: segment.SeatLabel,
			SeatName:  segment.SeatName,
			RoomId:    segment.RoomID,
			Start:     segment.Start,
			End:       segment.End,
		})
	}

	msg, err := h.LibraryClient.ReserveSmartSeatPlan(ctx, &libraryv1.ReserveSmartSeatPlanRequest{
		StuId:    uc.StudentId,
		Date:     req.Date,
		Segments: segments,
	})
	if err != nil {
		if libraryv1.IsNoAvailableSeatError(err) {
			return web.Response{}, errs.NO_AVAILABLE_SEAT_ERROR(err)
		}
		return web.Response{}, errs.RESERVE_SMART_SEAT_ERROR(err)
	}

	return web.Response{
		Msg: msg.Message,
	}, nil
}

// CancelSmartSeatPlan 取消智能选座
// @Summary 取消智能选座
// @Description 取消指定日期下整组智能选座预约（包含全部座位分段）
// @Tags library
// @Accept json
// @Produce json
// @Param Authorization header string true "Bearer Token"
// @Param request body CancelSmartSeatRequest true "取消智能选座请求"
// @Success 200 {object} web.Response "成功返回取消结果"
// @Failure 401 {object} web.Response "未登录"
// @Failure 422 {object} web.Response "参数错误，code=40002"
// @Failure 500 {object} web.Response "系统异常，取消失败"
// @Router /library/cancel_smart_seat [post]
func (h *LibraryHandler) CancelSmartSeatPlan(ctx *gin.Context, req CancelSmartSeatRequest, uc ijwt.UserClaims) (web.Response, error) {
	msg, err := h.LibraryClient.CancelSmartSeatPlan(ctx, &libraryv1.CancelSmartSeatPlanRequest{
		StuId: uc.StudentId,
		Date:  req.Date,
	})
	if err != nil {
		return web.Response{}, errs.CANCEL_SMART_SEAT_ERROR(err)
	}

	return web.Response{
		Msg: msg.Message,
	}, nil
}
