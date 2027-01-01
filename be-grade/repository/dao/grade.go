package dao

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/asynccnu/ccnubox-be/be-grade/domain"
	"github.com/asynccnu/ccnubox-be/be-grade/repository/model"
	"github.com/asynccnu/ccnubox-be/common/pkg/errorx"
	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type GradeDAO interface {
	FindGrades(ctx context.Context, studentID string, xnm, xqm int64) ([]model.Grade, error)
	SyncGrades(ctx context.Context, snapshot GradeSnapshot) (GradeSyncResult, error)
	UpdateGradeDetails(ctx context.Context, grades []model.Grade) error
	GetDistinctGradeType(ctx context.Context, studentID string) ([]string, error)
}

type GradeSnapshot struct {
	StudentID             string
	SourceSystem          string
	Grades                []model.Grade
	Unscored              []model.Grade // 只表示课程仍在上游，不能写入成绩或通知
	Invalid               []model.Grade // 学期等元数据异常，单独隔离，不参与旧身份确认
	Complete              bool
	ObservedAt            time.Time
	SuppressNotifications bool
}

// Notify 仅供本轮变更反馈和同班提速，通知发布只能读取 Outbox。
type GradeSyncResult struct {
	Changed []model.Grade
	Notify  []model.Grade
	Skipped []model.Grade // 身份或元数据异常的课程单独保留待核验，不阻断其他课程
}

type gradeKey struct {
	StudentID string
	JxbID     string
}

// 单独保留旧总分的 NULL 信息，不能把历史缺失成绩读成有效零分。
type storedGrade struct {
	model.Grade
	HasTotalScore bool
}

type gradeDAO struct{ db *gorm.DB }

func NewGradeDAO(db *gorm.DB) GradeDAO { return &gradeDAO{db: db} }

const maxGradeTransactionAttempts = 5

var (
	ErrGradeVersionChanged      = errors.New("grade changed while fetching details")
	ErrGradeIdentity            = errors.New("grade identity requires verification")
	errEmptyLegacyRekeyConflict = errors.New("empty legacy rekey requires conservative retry")
)

func (d *gradeDAO) FindGrades(ctx context.Context, studentID string, xnm, xqm int64) ([]model.Grade, error) {
	var grades []model.Grade
	query := d.db.WithContext(ctx).Where("student_id = ?", studentID)
	if xnm != 0 {
		query = query.Where("xnm = ?", xnm)
	}
	if xqm != 0 {
		query = query.Where("xqm = ?", xqm)
	}
	err := query.Find(&grades).Error
	return grades, err
}

func (d *gradeDAO) SyncGrades(ctx context.Context, snapshot GradeSnapshot) (GradeSyncResult, error) {
	if snapshot.ObservedAt.Unix() <= 0 || strings.TrimSpace(snapshot.StudentID) == "" || snapshot.SourceSystem == "" {
		return GradeSyncResult{}, errorx.New("dao: invalid grade snapshot")
	}
	// 分页完整不代表转换后的成绩完整，异常课程恢复前不能建立首次通知基线。
	snapshot.Complete = snapshot.Complete && len(snapshot.Invalid) == 0
	for _, batch := range [][]model.Grade{snapshot.Grades, snapshot.Unscored, snapshot.Invalid} {
		for _, grade := range batch {
			if grade.StudentId != snapshot.StudentID {
				return GradeSyncResult{}, errorx.New("dao: snapshot student mismatch")
			}
		}
	}
	grades, skipped, err := prepareGradeSnapshot(snapshot.Grades)
	if err != nil {
		return GradeSyncResult{}, d.gradeSyncError(ctx, snapshot, err)
	}
	var result GradeSyncResult
	// A database collation can consider two *new* snapshot keys identical
	// even if the Go map and pre-write occupancy check are different.
	// If an attempted repair encounters a duplicate, roll back the whole
	// transaction and retry with the repair disabled; never guess collation
	// rules or let a best-effort historic repair break ordinary sync.
	disableEmptyRekey := false
	err = d.gradeTransaction(ctx, func(tx *gorm.DB) (attemptErr error) {
		rekeyPlanned := false
		defer func() {
			if rekeyPlanned && isDuplicateGradeKey(attemptErr) {
				disableEmptyRekey = true
				attemptErr = errors.Join(errEmptyLegacyRekeyConflict, attemptErr)
			}
		}()
		result = GradeSyncResult{Skipped: append([]model.Grade(nil), skipped...)}
		result.Skipped = append(result.Skipped, snapshot.Invalid...)
		state, created, err := lockGradeSyncState(tx, snapshot.StudentID)
		if err != nil {
			return err
		}
		var existing []storedGrade
		if err := tx.Model(&model.Grade{}).Select("*, cj IS NOT NULL AS has_total_score").
			Clauses(clause.Locking{Strength: "UPDATE"}).Where("student_id = ?", snapshot.StudentID).Find(&existing).Error; err != nil {
			return err
		}
		// 只在本事务新建状态时继承旧基线，不能把首次导入后留下的未初始化状态误认成老用户。
		inheritedBaseline := created && len(existing) > 0
		notifyEnabled := !snapshot.SuppressNotifications && (state.InitializedAt != 0 || inheritedBaseline)
		byClass, byIdentity := map[string]storedGrade{}, map[string]storedGrade{}
		for _, grade := range existing {
			byClass[grade.JxbId] = grade
			if grade.NotificationID != nil && grade.ValidNotificationState() {
				byIdentity[grade.NotificationIdentity()] = grade
			}
		}
		var aliases []model.GradeIdentityAlias
		if err := tx.Where("student_id = ? AND source_system = ? AND alias_kind = ?", snapshot.StudentID, snapshot.SourceSystem, "jxb_id").Find(&aliases).Error; err != nil {
			return err
		}
		byAlias := map[string]string{}
		for _, alias := range aliases {
			byAlias[alias.AliasValue] = alias.NotificationID
		}
		// 原始空键历史行仅允许回到已有的本地伪键语义，绝不据此确认通知身份。
		var rekeys map[string]storedGrade
		if snapshot.Complete && !disableEmptyRekey {
			rekeys = planEmptyLegacyRekeys(existing, grades, skipped, snapshot.Unscored, byClass, byAlias)
			for key := range rekeys {
				available, err := emptyLegacyRekeyTargetAvailable(tx, snapshot, key)
				if err != nil {
					return err
				}
				if !available {
					delete(rekeys, key)
				}
			}
		}
		rekeyPlanned = len(rekeys) > 0
		unmatchedLegacy := unconfirmedLegacyGrades(existing, grades, skipped, snapshot.Unscored, byAlias, rekeyPlanned)
		seen := map[string]bool{}
		for _, grade := range grades {
			old, exists := byClass[grade.JxbId]
			if !exists {
				old, exists = rekeys[grade.JxbId]
			}
			aliasID, confirmed := byAlias[grade.JxbId]
			if confirmed {
				mapped, ok := byIdentity[aliasID]
				if !ok || (exists && old.NotificationIdentity() != aliasID) {
					return ErrGradeIdentity
				}
				old, exists = mapped, true
			}
			if exists && !old.ValidNotificationState() {
				return ErrGradeIdentity
			}
			scoreChanged := !exists || !old.HasTotalScore || old.Cj != grade.Cj
			storageChanged := !exists || !old.HasTotalScore || old.JxbId != grade.JxbId || !isGradeEqual(old.Grade, grade)
			trackScore := confirmed || !isPseudoGradeID(grade)
			if !confirmed && exists && isPseudoGradeID(old.Grade) &&
				(old.NotificationID != nil || old.Kcmc != grade.Kcmc || old.Xnm != grade.Xnm || old.Xqm != grade.Xqm) {
				result.Skipped = append(result.Skipped, grade)
				continue
			}
			if !exists && !confirmed && couldMatchLegacyGrade(grade, unmatchedLegacy) {
				// 只隔离可能对应旧伪 ID 的课程，不能阻断其他学期的新课。
				result.Skipped = append(result.Skipped, grade)
				continue
			}
			reason := "first_published"
			if exists {
				grade.NotificationID, grade.ScoreVersion = old.NotificationID, old.ScoreVersion
				grade.ChangeVersion = old.ChangeVersion
				grade.RegularGradePercent, grade.RegularGrade = old.RegularGradePercent, old.RegularGrade
				grade.FinalGradePercent, grade.FinalGrade = old.FinalGradePercent, old.FinalGrade
				if storageChanged {
					grade.ChangeVersion++
				}
				if scoreChanged && trackScore {
					grade.ScoreVersion++
					if old.HasTotalScore {
						reason = "score_changed"
					}
				}
			} else {
				grade.ChangeVersion, grade.ScoreVersion = 1, 0
				grade.NotificationID = nil
			}
			if trackScore && (!exists || scoreChanged) && grade.NotificationID == nil {
				id, err := model.NewNotificationID()
				if err != nil {
					return err
				}
				grade.NotificationID, grade.ScoreVersion = &id, 1
			}
			if !grade.ValidNotificationState() {
				return ErrGradeIdentity
			}
			if grade.NotificationID != nil {
				id := grade.NotificationIdentity()
				if seen[id] {
					return ErrGradeIdentity
				}
				seen[id] = true
			}
			if storageChanged {
				if exists {
					if err := tx.Model(&model.Grade{}).Where("student_id = ? AND jxb_id = ?", old.StudentId, old.JxbId).
						Select(gradeUpdateColumns(false)).Updates(&grade).Error; err != nil {
						return err
					}
				} else if err := tx.Create(&grade).Error; err != nil {
					return err
				}
				result.Changed = append(result.Changed, grade)
			}
			if grade.NotificationID != nil && !confirmed && storageChanged && !isPseudoGradeID(grade) {
				alias := model.GradeIdentityAlias{
					StudentID: snapshot.StudentID, SourceSystem: snapshot.SourceSystem,
					AliasKind: "jxb_id", AliasValue: grade.JxbId, NotificationID: grade.NotificationIdentity(),
				}
				if err := tx.Create(&alias).Error; err != nil {
					return err
				}
			}
			if notifyEnabled && trackScore && scoreChanged {
				event, err := domain.NewGradeNotification(grade, reason, snapshot.ObservedAt.Unix())
				if err != nil {
					return err
				}
				if err := tx.Create(&event).Error; err != nil {
					return err
				}
				result.Notify = append(result.Notify, grade)
			}
		}
		if len(result.Skipped) > 0 {
			if err := saveGradeSyncIssue(tx, snapshot, errorx.New("grade identity or metadata requires verification")); err != nil {
				return err
			}
		}
		// 部分导入先留下未初始化状态，后续完整同步不能把它误认成历史基线。
		if !snapshot.SuppressNotifications && state.InitializedAt == 0 && (inheritedBaseline || snapshot.Complete) {
			state.InitializedAt = snapshot.ObservedAt.Unix()
		}
		state.LastSuccessAt = snapshot.ObservedAt.Unix()
		return tx.Save(&state).Error
	})
	if err != nil {
		return GradeSyncResult{}, d.gradeSyncError(ctx, snapshot, err)
	}
	return result, nil
}

// 缺失时插入状态，并发冲突由外层重试；不依赖 INSERT 的 RowsAffected 判断首次创建。
func lockGradeSyncState(tx *gorm.DB, studentID string) (model.GradeSyncState, bool, error) {
	var state model.GradeSyncState
	query := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("student_id = ?", studentID).Limit(1).Find(&state)
	if query.Error != nil || query.RowsAffected > 0 {
		return state, false, query.Error
	}
	state.StudentID = studentID
	return state, true, tx.Create(&state).Error
}

func unconfirmedLegacyGrades(existing []storedGrade, grades, skipped, unscored []model.Grade, aliases map[string]string, emptyRekeyed bool) []model.Grade {
	present := map[string]bool{}
	matched := map[string]bool{}
	// 冲突或暂未发布成绩的旧课仍在快照中，不能因单独跳过它而阻断其他新课。
	for _, batch := range [][]model.Grade{grades, skipped, unscored} {
		for _, grade := range batch {
			key := grade.LocalJxbID()
			if key == "" {
				continue
			}
			present[key] = true
			if id, ok := aliases[key]; ok {
				matched[id] = true
			}
		}
	}
	var unmatched []model.Grade
	for _, old := range existing {
		if !isPseudoGradeID(old.Grade) || present[old.JxbId] || (old.JxbId == "" && emptyRekeyed) {
			continue
		}
		if id := old.NotificationIdentity(); old.NotificationID != nil && old.ValidNotificationState() && (matched[id] || aliases[old.JxbId] == id) {
			continue
		}
		unmatched = append(unmatched, old.Grade)
	}
	return unmatched
}

// planEmptyLegacyRekeys 只修复真正存成空主键的历史行。同一学生最多有一条
// 空键行；必须有唯一、未冲突的同名同学期伪键候选，且不存在真实课程竞争、
// 已有伪键行或别名。只在完整快照下调用；此计划在同一学生同步事务内更新旧主键，
// 沿用原明细和变更版本。它不建立真实教学班或通知身份。
func planEmptyLegacyRekeys(existing []storedGrade, grades, skipped, unscored []model.Grade,
	byClass map[string]storedGrade, aliases map[string]string) map[string]storedGrade {
	old, ok := byClass[""]
	if !ok || old.NotificationID != nil || !old.ValidNotificationState() {
		return nil
	}
	key := old.LocalJxbID()
	if key == "" || utf8.RuneCountInString(key) > 100 {
		return nil
	}
	if _, occupied := byClass[key]; occupied {
		return nil
	}
	if _, aliased := aliases[key]; aliased {
		return nil
	}
	if _, aliased := aliases[""]; aliased {
		return nil
	}
	var matched model.Grade
	var found bool
	for _, candidate := range grades {
		if candidate.JxbId == key && isPseudoGradeID(candidate) &&
			candidate.Kcmc == old.Kcmc && candidate.Xnm == old.Xnm && candidate.Xqm == old.Xqm &&
			(old.KcId == "" || candidate.KcId == old.KcId) {
			matched, found = candidate, true
			break
		}
	}
	if !found {
		return nil
	}
	// Even if the historical KcId is missing, a recorded ID supplied by the
	// exact pseudo-key candidate must not conflict with another row/candidate.
	reference := old.Grade
	if reference.KcId == "" {
		reference.KcId = matched.KcId
	}
	for _, candidate := range grades {
		if candidate.JxbId != key && competesForEmptyLegacy(reference, candidate) {
			return nil
		}
	}
	for _, other := range existing {
		if other.JxbId != "" && competesForEmptyLegacy(reference, other.Grade) {
			return nil
		}
	}
	for _, batch := range [][]model.Grade{skipped, unscored} {
		for _, candidate := range batch {
			if competesForEmptyLegacy(reference, candidate) {
				return nil
			}
		}
	}
	return map[string]storedGrade{key: old}
}

// Use database equality (collation, trailing spaces, etc.) rather than only
// Go string equality before changing a primary key. The student's sync state
// and existing rows are locked in the same transaction.
func emptyLegacyRekeyTargetAvailable(tx *gorm.DB, snapshot GradeSnapshot, key string) (bool, error) {
	var count int64
	if err := tx.Model(&model.Grade{}).Where("student_id = ? AND jxb_id = ?", snapshot.StudentID, key).Count(&count).Error; err != nil {
		return false, err
	}
	if count != 0 {
		return false, nil
	}
	if err := tx.Model(&model.GradeIdentityAlias{}).
		Where("student_id = ? AND source_system = ? AND alias_kind = ? AND alias_value IN ?", snapshot.StudentID, snapshot.SourceSystem, "jxb_id", []string{key, ""}).
		Count(&count).Error; err != nil {
		return false, err
	}
	return count == 0, nil
}

// 同记录 ID 始终可能竞争，即使学期不同（沿用 couldMatchLegacyGrade）。
// 否则明确不同学年/学期才能排除同名或未识别的竞争者。
// 非法或未知学期不构成排除证据。此函数只用于收紧空键修复，不执行身份确认。
func competesForEmptyLegacy(old, candidate model.Grade) bool {
	oldID, candidateID := strings.TrimSpace(old.KcId), strings.TrimSpace(candidate.KcId)
	if oldID != "" && oldID == candidateID {
		return true
	}
	if candidate.Xnm > 0 && old.Xnm != candidate.Xnm {
		return false
	}
	if candidate.Xqm >= 1 && candidate.Xqm <= 3 && old.Xqm != candidate.Xqm {
		return false
	}
	// 如果没有明确不同学期，学期自身不完整也不能排除改名竞争者。
	if candidate.Xnm <= 0 || candidate.Xqm < 1 || candidate.Xqm > 3 {
		return true
	}
	candidateName := strings.TrimSpace(candidate.Kcmc)
	// 无课程名和记录 ID 时也无法排除竞争，不根据不完整身份迁移。
	return (candidateID == "" && candidateName == "") || strings.TrimSpace(old.Kcmc) == candidateName
}

func couldMatchLegacyGrade(grade model.Grade, legacy []model.Grade) bool {
	for _, old := range legacy {
		if grade.KcId != "" && grade.KcId == old.KcId {
			return true
		}
		if grade.Xnm > 0 && old.Xnm > 0 && grade.Xnm != old.Xnm {
			continue
		}
		if grade.Xqm >= 1 && grade.Xqm <= 3 && old.Xqm >= 1 && old.Xqm <= 3 && grade.Xqm != old.Xqm {
			continue
		}
		// 学期只用于缩小隔离范围，不确认身份；同学期改名或学期缺失时仍需核验。
		return true
	}
	return false
}

func (d *gradeDAO) gradeSyncError(ctx context.Context, snapshot GradeSnapshot, err error) error {
	if !errors.Is(err, ErrGradeIdentity) {
		return err
	}
	if saveErr := saveGradeSyncIssue(d.db.WithContext(ctx), snapshot, err); saveErr != nil {
		return errors.Join(err, saveErr)
	}
	return err
}

func saveGradeSyncIssue(db *gorm.DB, snapshot GradeSnapshot, cause error) error {
	// 原始快照只包含结构化成绩，不含 Cookie、Token 或教务原始响应。
	payload, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	issue := model.GradeSyncIssue{StudentID: snapshot.StudentID, Payload: string(payload), LastError: cause.Error()}
	return db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&issue).Error
}

func (d *gradeDAO) UpdateGradeDetails(ctx context.Context, grades []model.Grade) error {
	grades, err := prepareGradeBatch(grades)
	if err != nil || len(grades) == 0 {
		return err
	}
	return d.gradeTransaction(ctx, func(tx *gorm.DB) error {
		for _, grade := range grades {
			var old model.Grade
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&old, "student_id = ? AND jxb_id = ?", grade.StudentId, grade.JxbId).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if gradeDetailsEqual(old, grade) {
				continue
			}
			if old.ChangeVersion != grade.ChangeVersion {
				return ErrGradeVersionChanged
			}
			grade.ChangeVersion++
			if err := tx.Model(&model.Grade{}).Where("student_id = ? AND jxb_id = ?", grade.StudentId, grade.JxbId).
				Select(gradeUpdateColumns(true)).Updates(&grade).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (d *gradeDAO) gradeTransaction(ctx context.Context, fn func(*gorm.DB) error) error {
	var err error
	for attempt := 1; attempt <= maxGradeTransactionAttempts; attempt++ {
		err = d.db.WithContext(ctx).Transaction(fn)
		if err == nil || ctx.Err() != nil || !isRetryableGradeTransactionError(err) || attempt == maxGradeTransactionAttempts {
			return err
		}
		timer := time.NewTimer(time.Duration(attempt) * 10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return err
}

// 空教学班沿用旧本地键，但不赋予通知身份；同名同学期的冲突记录必须整组隔离。
func prepareGradeSnapshot(grades []model.Grade) ([]model.Grade, []model.Grade, error) {
	normalized := make([]model.Grade, 0, len(grades))
	var skipped []model.Grade
	seen := map[gradeKey]model.Grade{}
	ambiguous := map[gradeKey]bool{}
	for _, grade := range grades {
		if strings.TrimSpace(grade.StudentId) == "" || math.IsNaN(float64(grade.Cj)) || math.IsInf(float64(grade.Cj), 0) {
			return nil, nil, errorx.New("dao: invalid grade student or total score")
		}
		grade.JxbId = grade.LocalJxbID()
		if grade.JxbId == "" {
			skipped = append(skipped, grade)
			continue
		}
		key := gradeKey{StudentID: grade.StudentId, JxbID: grade.JxbId}
		if previous, ok := seen[key]; ok && isPseudoGradeID(grade) &&
			(!isGradeEqual(previous, grade) || !gradeDetailsEqual(previous, grade) || previous.ChangeVersion != grade.ChangeVersion) {
			ambiguous[key] = true
		}
		seen[key] = grade
		normalized = append(normalized, grade)
	}
	candidates := make([]model.Grade, 0, len(normalized))
	for _, grade := range normalized {
		if ambiguous[gradeKey{StudentID: grade.StudentId, JxbID: grade.JxbId}] {
			skipped = append(skipped, grade)
			continue
		}
		candidates = append(candidates, grade)
	}
	prepared, err := prepareGradeBatch(candidates)
	return prepared, skipped, err
}

func prepareGradeBatch(grades []model.Grade) ([]model.Grade, error) {
	result := make([]model.Grade, 0, len(grades))
	seen := map[gradeKey]model.Grade{}
	for _, grade := range grades {
		if strings.TrimSpace(grade.StudentId) == "" {
			return nil, errorx.New("dao: grade student is empty")
		}
		if strings.TrimSpace(grade.JxbId) == "" {
			return nil, ErrGradeIdentity
		}
		if math.IsNaN(float64(grade.Cj)) || math.IsInf(float64(grade.Cj), 0) {
			return nil, errorx.New("dao: invalid total score")
		}
		key := gradeKey{StudentID: grade.StudentId, JxbID: grade.JxbId}
		if previous, ok := seen[key]; ok {
			if !isGradeEqual(previous, grade) || !gradeDetailsEqual(previous, grade) || previous.ChangeVersion != grade.ChangeVersion {
				return nil, errorx.New("dao: conflicting grades in snapshot")
			}
			continue
		}
		seen[key] = grade
		result = append(result, grade)
	}
	return result, nil
}

func isDuplicateGradeKey(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		return mysqlErr.Number == 1062
	}
	// SQLite is the disposable integration-test dialect. Its extended
	// constraint code is exposed as this stable driver error text, without
	// adding the cgo SQLite driver to the production DAO imports.
	return strings.HasPrefix(strings.ToLower(err.Error()), "unique constraint failed:")
}

func isRetryableGradeTransactionError(err error) bool {
	if errors.Is(err, errEmptyLegacyRekeyConflict) {
		return true
	}
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		switch mysqlErr.Number {
		case 1062, 1205, 1213:
			return true
		}
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "database is locked") || strings.Contains(message, "database table is locked")
}

func gradeUpdateColumns(detail bool) []string {
	if detail {
		return []string{"regular_grade_percent", "regular_grade", "final_grade_percent", "final_grade", "change_version"}
	}
	return []string{"jxb_id", "kc_id", "kcmc", "xnm", "xqm", "xf", "kcxzmc", "kclbmc", "kcbj", "jd", "cj", "change_version", "notification_id", "score_version"}
}

func isPseudoGradeID(g model.Grade) bool {
	return !g.HasRealJxbID()
}

func gradeDetailsEqual(a, b model.Grade) bool {
	return a.RegularGradePercent == b.RegularGradePercent && a.RegularGrade == b.RegularGrade &&
		a.FinalGradePercent == b.FinalGradePercent && a.FinalGrade == b.FinalGrade
}

func isGradeEqual(a, b model.Grade) bool {
	return a.Kcmc == b.Kcmc && a.KcId == b.KcId && a.Xnm == b.Xnm && a.Xqm == b.Xqm && a.Xf == b.Xf &&
		a.Kcxzmc == b.Kcxzmc && a.Kclbmc == b.Kclbmc && a.Kcbj == b.Kcbj && a.Jd == b.Jd && a.Cj == b.Cj
}

func (d *gradeDAO) GetDistinctGradeType(ctx context.Context, studentID string) ([]string, error) {
	var results []string
	err := d.db.WithContext(ctx).Model(&model.Grade{}).Where("student_id = ?", studentID).Distinct("kcxzmc").Pluck("kcxzmc", &results).Error
	return results, err
}
