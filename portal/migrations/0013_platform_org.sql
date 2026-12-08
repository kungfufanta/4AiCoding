-- 0013_platform_org.sql — R1: org platform + vai trò nhân viên
-- (PLATFORM_RLS_PLAN §4.1, §4.2, §5.1, §5.2, §5.3, §7 R1).
--
-- Hai loại org: kind = 'platform' (đúng một org: Devhub Solutions) và
-- kind = 'customer' (mọi org còn lại). Nhân viên nền tảng = thành viên
-- của org platform; quyền của họ đọc từ membership qua hàm DEFINER
-- app_platform_role() (bản R0 đọc password_logins — bỏ).
--
-- Seed org platform KHÔNG nằm ở đây (slug và owner tùy môi trường):
-- tenants.EnsurePlatformOrg chạy lúc khởi động bằng login migration
-- (table owner, bypass RLS), đọc env PORTAL_PLATFORM_ORG_SLUG/NAME
-- và gán bootstrap admin làm owner.
--
-- Hàm DEFINER: SET search_path = public, REVOKE ALL FROM PUBLIC,
-- GRANT EXECUTE TO portal_app (chống search_path injection).

-- === 1. orgs.kind / status (plan §4.1) ===============================

ALTER TABLE orgs
  ADD COLUMN kind TEXT NOT NULL DEFAULT 'customer'
      CHECK (kind IN ('platform','customer')),
  ADD COLUMN status TEXT NOT NULL DEFAULT 'active'
      CHECK (status IN ('pending','active','suspended')),
  ADD COLUMN status_reason TEXT NOT NULL DEFAULT '',
  ADD COLUMN status_changed_at TIMESTAMPTZ NULL;

-- Đúng một org platform: index duy nhất trên biểu thức hằng, chỉ áp
-- dụng cho dòng kind = 'platform'.
CREATE UNIQUE INDEX IF NOT EXISTS orgs_one_platform
    ON orgs ((true)) WHERE kind = 'platform';

-- === 2. app_platform_role(): thay bản tạm R0 (plan §4.2) =============
-- R0 trả 'admin' khi app.user_id có dòng trong password_logins.
-- R1: role thật của app.user_id trong org platform (owner/admin/
-- billing/member), NULL khi không phải nhân viên. SECURITY DEFINER
-- để không đệ quy policy (memberships cũng có RLS); chỉ đọc GUC
-- app.user_id, không nhận tham số tự do.
--
-- plpgsql, KHÔNG phải LANGUAGE sql: một hàm SQL nằm trong policy qual
-- có thể bị planner mở (inline) thành quét bảng ngay trong quá trình
-- rewrite của chính policy trên memberships/orgs, gây "infinite
-- recursion detected in policy" khi một policy WITH CHECK khác quét
-- lại bảng đó (tái hiện trên PG16). plpgsql luôn chạy như hộp đen,
-- giữ ngữ cảnh DEFINER (owner bypass RLS).

CREATE OR REPLACE FUNCTION app_platform_role() RETURNS TEXT
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path = public AS $$
DECLARE
  v_role TEXT;
BEGIN
  SELECT m.role INTO v_role FROM memberships m JOIN orgs o ON o.id = m.org_id
  WHERE o.kind = 'platform'
    AND m.user_id = NULLIF(current_setting('app.user_id', true), '')::uuid;
  RETURN v_role;
END;
$$;

REVOKE ALL ON FUNCTION app_platform_role() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION app_platform_role() TO portal_app;

-- === 3. app_platform_can(need): chế độ nền tảng (plan §4.2) ==========
-- Chế độ nền tảng = app.org_id rỗng (không đang thao tác trong org
-- khách nào) VÀ là nhân viên đủ mức. p_need:
--   'read'    — mọi role của nhân viên
--   'billing' — owner, admin, billing
--   'admin'   — owner, admin
--   'owner'   — chỉ owner
-- Policy gọi dạng (SELECT app_platform_can('x')) để Postgres tính một
-- lần mỗi câu lệnh (initplan) thay vì một lần mỗi dòng.

CREATE OR REPLACE FUNCTION app_platform_can(p_need TEXT) RETURNS BOOLEAN
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path = public AS $$
DECLARE
  v_role TEXT;
BEGIN
  IF NULLIF(current_setting('app.org_id', true), '') IS NOT NULL THEN
    RETURN false; -- đang ở chế độ org khách, không phải nền tảng
  END IF;
  v_role := app_platform_role();
  RETURN CASE p_need
    WHEN 'read'    THEN v_role IS NOT NULL
    WHEN 'billing' THEN v_role IN ('owner','admin','billing')
    WHEN 'admin'   THEN v_role IN ('owner','admin')
    WHEN 'owner'   THEN v_role = 'owner'
    ELSE false
  END;
END;
$$;

REVOKE ALL ON FUNCTION app_platform_can(TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION app_platform_can(TEXT) TO portal_app;

-- app_org_role() giữ nguyên ngữ nghĩa từ R0 (0012) nhưng chuyển sang
-- plpgsql vì cùng lý do đệ quy phía trên (0012 bản SQL vẫn chạy vì
-- R0 chưa có nhánh nhân viên trong memberships_select; 0013 thêm
-- nhánh đó nên hàm cũng phải hộp đen).

CREATE OR REPLACE FUNCTION app_org_role() RETURNS TEXT
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path = public AS $$
DECLARE
  v_role TEXT;
BEGIN
  SELECT m.role INTO v_role FROM memberships m
  WHERE m.org_id  = NULLIF(current_setting('app.org_id', true), '')::uuid
    AND m.user_id = NULLIF(current_setting('app.user_id', true), '')::uuid;
  RETURN v_role;
END;
$$;

REVOKE ALL ON FUNCTION app_org_role() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION app_org_role() TO portal_app;

-- app_org_is_platform(p_org): org có phải org platform không. Cần một
-- hàm DEFINER thay vì quét orgs ngay trong policy memberships: nhánh
-- "org platform" của các policy memberships mà quét orgs sẽ tạo vòng
-- memberships → orgs → memberships (orgs_select có EXISTS trên
-- memberships) → "infinite recursion detected". Tham số p_org luôn là
-- org_id của dòng đang kiểm tra (không phải tham số tự do chéo org).

CREATE OR REPLACE FUNCTION app_org_is_platform(p_org UUID) RETURNS BOOLEAN
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path = public AS $$
DECLARE
  v_kind TEXT;
BEGIN
  SELECT kind INTO v_kind FROM orgs WHERE id = p_org;
  RETURN COALESCE(v_kind = 'platform', false);
END;
$$;

REVOKE ALL ON FUNCTION app_org_is_platform(UUID) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION app_org_is_platform(UUID) TO portal_app;


-- === 4. orgs: policy tách theo lệnh + nhánh nhân viên (plan §5.1) ====

DROP POLICY IF EXISTS orgs_select ON orgs;
CREATE POLICY orgs_select ON orgs FOR SELECT
    USING (
        id = NULLIF(current_setting('app.org_id', true), '')::uuid
        OR EXISTS (
            SELECT 1 FROM memberships m
            WHERE m.org_id = orgs.id
              AND m.user_id = NULLIF(current_setting('app.user_id', true), '')::uuid
        )
        OR (SELECT app_platform_can('read'))
    );

-- INSERT qua portal_app chỉ tạo org customer gắn với app.org_id
-- (BootstrapTx). Org kind='platform' không bao giờ insert được qua
-- portal_app — chỉ EnsurePlatformOrg (login migration) tạo. P(admin)
-- tạo org mới là R4 (đi kèm signup_mode).
DROP POLICY IF EXISTS orgs_insert ON orgs;
CREATE POLICY orgs_insert ON orgs FOR INSERT
    WITH CHECK (
        id = NULLIF(current_setting('app.org_id', true), '')::uuid
        AND kind = 'customer'
    );

-- UPDATE: owner/admin trong org đang thao tác, hoặc nhân viên đủ mức
-- admin ở chế độ nền tảng. Trigger orgs_guard bên dưới chặn sửa
-- kind/status/plan_id vượt quyền.
DROP POLICY IF EXISTS orgs_update ON orgs;
CREATE POLICY orgs_update ON orgs FOR UPDATE
    USING (
        (
            id = NULLIF(current_setting('app.org_id', true), '')::uuid
            AND (SELECT app_org_role()) IN ('owner', 'admin')
        )
        OR (SELECT app_platform_can('admin'))
    )
    WITH CHECK (
        (
            id = NULLIF(current_setting('app.org_id', true), '')::uuid
            AND (SELECT app_org_role()) IN ('owner', 'admin')
        )
        OR (SELECT app_platform_can('admin'))
    );

-- DELETE: chỉ platform owner (khách không tự xóa org — plan §5.1).
-- R0 chặn hoàn toàn (USING (false)); R1 mở cho nền tảng.
DROP POLICY IF EXISTS orgs_delete ON orgs;
CREATE POLICY orgs_delete ON orgs FOR DELETE
    USING ((SELECT app_platform_can('owner')));

-- === 4b. orgs_guard: chặn sửa kind/status/plan_id (plan §5.1) ========
-- kind không bao giờ đổi được, kể cả với nhân viên nền tảng (case 4,
-- plan §8). status/status_reason/plan_id chỉ nhân viên đủ mức admin
-- mới sửa được (API sửa status là R4). Login migration (không có
-- app.user_id) đi qua — EnsurePlatformOrg chạy bằng quyền owner.
-- Đây là cách vá L1 của R0, mở rộng cho các cột mới của R1.

CREATE OR REPLACE FUNCTION orgs_guard_trigger() RETURNS TRIGGER
LANGUAGE plpgsql SECURITY DEFINER SET search_path = public AS $$
BEGIN
  IF NULLIF(current_setting('app.user_id', true), '') IS NULL THEN
    RETURN NEW;
  END IF;
  IF NEW.kind IS DISTINCT FROM OLD.kind THEN
    RAISE EXCEPTION 'insufficient_privilege: orgs.kind is immutable'
      USING ERRCODE = '42501';
  END IF;
  IF (NEW.status IS DISTINCT FROM OLD.status
      OR NEW.status_reason IS DISTINCT FROM OLD.status_reason
      OR NEW.plan_id IS DISTINCT FROM OLD.plan_id)
     AND NOT (SELECT app_platform_can('admin')) THEN
    RAISE EXCEPTION
      'insufficient_privilege: orgs.status/plan_id are platform-managed'
      USING ERRCODE = '42501';
  END IF;
  RETURN NEW;
END;
$$;

REVOKE ALL ON FUNCTION orgs_guard_trigger() FROM PUBLIC;
-- Trigger orgs_guard đã tạo ở 0012, chạy tiếp với hàm mới.

-- === 5. memberships: nhánh nhân viên (plan §5.2) =====================
-- Membership của org platform chỉ do platform owner quản lý (case 3:
-- platform admin không tự thêm được nhân viên). Chế độ nền tảng =
-- app.org_id rỗng; nhánh "org platform" nhận diện bằng hàm DEFINER
-- app_org_is_platform(org_id) — quét orgs trực tiếp trong policy sẽ
-- tạo vòng memberships → orgs → memberships (orgs_select EXISTS trên
-- memberships) và Postgres báo infinite recursion (PG16).

-- LƯU Ý PG16: gọi app_platform_can TRỰC TIẾP, không bọc (SELECT ...).
-- Cơ chế rewrite của Postgres (rewriteHandler.c fireRIRrules): khi một
-- policy có SubLink thì bảng được đẩy vào stack RIR; memberships_insert
-- WITH CHECK có SubLink quét lại memberships (nhánh org mới), và nếu
-- memberships_select cũng có SubLink thì memberships bị đẩy lần hai →
-- "infinite recursion detected". Gọi thẳng hàm plpgsql (không phải
-- SubLink) thì policy select không có SubLink → không đệ quy. Bảng
-- memberships nhỏ nên gọi mỗi dòng không ảnh hưởng hiệu năng.
DROP POLICY IF EXISTS memberships_select ON memberships;
CREATE POLICY memberships_select ON memberships FOR SELECT
    USING (
        user_id = NULLIF(current_setting('app.user_id', true), '')::uuid
        OR org_id = NULLIF(current_setting('app.org_id', true), '')::uuid
        OR app_platform_can('read')
    );

-- INSERT: giữ nhánh R0 (owner đầu tiên của org mới qua BootstrapTx;
-- invite đi qua accept_invite DEFINER), cộng nhánh platform owner
-- thêm nhân viên vào org platform (route /api/platform/staff).
DROP POLICY IF EXISTS memberships_insert ON memberships;
CREATE POLICY memberships_insert ON memberships FOR INSERT
    WITH CHECK (
        (
            org_id = NULLIF(current_setting('app.org_id', true), '')::uuid
            AND role = 'owner'
            AND NOT EXISTS (
                SELECT 1 FROM memberships m
                WHERE m.org_id = NULLIF(current_setting('app.org_id', true), '')::uuid
            )
        )
        OR (
            (SELECT app_platform_can('owner'))
            AND (SELECT app_org_is_platform(org_id))
        )
    );

-- UPDATE: nhánh R0 (owner/admin đổi role người khác trong org đang
-- thao tác; role owner chỉ owner đụng được), cộng platform owner sửa
-- role nhân viên của org platform (kể cả dòng owner — Go đã chặn).
DROP POLICY IF EXISTS memberships_update ON memberships;
CREATE POLICY memberships_update ON memberships FOR UPDATE
    USING (
        (
            org_id = NULLIF(current_setting('app.org_id', true), '')::uuid
            AND (SELECT app_org_role()) IN ('owner', 'admin')
            AND user_id <> NULLIF(current_setting('app.user_id', true), '')::uuid
            AND (role <> 'owner' OR (SELECT app_org_role()) = 'owner')
        )
        OR (
            (SELECT app_platform_can('owner'))
            AND (SELECT app_org_is_platform(org_id))
        )
    )
    WITH CHECK (
        (
            org_id = NULLIF(current_setting('app.org_id', true), '')::uuid
            AND (SELECT app_org_role()) IN ('owner', 'admin')
            AND user_id <> NULLIF(current_setting('app.user_id', true), '')::uuid
            AND (role <> 'owner' OR (SELECT app_org_role()) = 'owner')
        )
        OR (
            (SELECT app_platform_can('owner'))
            AND (SELECT app_org_is_platform(org_id))
        )
    );

-- DELETE: nhánh R0 (gỡ thành viên khác / tự rời org), cộng platform
-- owner gỡ nhân viên khỏi org platform.
DROP POLICY IF EXISTS memberships_delete ON memberships;
CREATE POLICY memberships_delete ON memberships FOR DELETE
    USING (
        (
            org_id = NULLIF(current_setting('app.org_id', true), '')::uuid
            AND (
                ((SELECT app_org_role()) IN ('owner', 'admin')
                 AND user_id <> NULLIF(current_setting('app.user_id', true), '')::uuid
                 AND role <> 'owner')
                OR (user_id = NULLIF(current_setting('app.user_id', true), '')::uuid
                    AND role <> 'owner')
            )
        )
        OR (
            (SELECT app_platform_can('owner'))
            AND (SELECT app_org_is_platform(org_id))
        )
    );

-- === 6. model_connections: ghi nền tảng = P(admin) (plan §5.3) =======
-- R0: (SELECT app_platform_role()) IS NOT NULL — mọi nhân viên đều
-- ghi được dòng org_id NULL. Plan §5.3: chỉ admin/owner. Đây là chỗ
-- thay hàm tạm R0 bằng cửa duy nhất app_platform_can.

DROP POLICY IF EXISTS model_connections_insert ON model_connections;
DROP POLICY IF EXISTS model_connections_update ON model_connections;
DROP POLICY IF EXISTS model_connections_delete ON model_connections;

CREATE POLICY model_connections_insert ON model_connections FOR INSERT
    WITH CHECK (
        (org_id IS NULL
         AND (SELECT app_platform_can('admin')))
        OR org_id = NULLIF(current_setting('app.org_id', true), '')::uuid
    );

CREATE POLICY model_connections_update ON model_connections FOR UPDATE
    USING (
        (org_id IS NULL
         AND (SELECT app_platform_can('admin')))
        OR org_id = NULLIF(current_setting('app.org_id', true), '')::uuid
    )
    WITH CHECK (
        (org_id IS NULL
         AND (SELECT app_platform_can('admin')))
        OR org_id = NULLIF(current_setting('app.org_id', true), '')::uuid
    );

CREATE POLICY model_connections_delete ON model_connections FOR DELETE
    USING (
        (org_id IS NULL
         AND (SELECT app_platform_can('admin')))
        OR org_id = NULLIF(current_setting('app.org_id', true), '')::uuid
    );

-- === 7. audit_events: nhân viên ghi được log (plan §5.6) =============
-- 0002 audit_tenant (FOR ALL) chỉ cho ghi khi org_id = app.org_id —
-- rỗng ở chế độ nền tảng. Thêm policy INSERT permissive: nhân viên ở
-- chế độ nền tảng ghi được audit cho org bị tác động (mọi thao tác
-- nền tảng đều ghi log — /api/platform/staff dùng ngay ở R1; các
-- route nền tảng khác nối vào ở R4/R5). SELECT giữ nguyên audit_tenant
-- (nhân viên xem log nền tảng qua nhánh riêng của bảng tenant là R5).

CREATE POLICY audit_platform_insert ON audit_events FOR INSERT
    WITH CHECK ((SELECT app_platform_can('read')));

-- SELECT giữ nguyên từ 0009/0012 (mọi org đọc metadata nền tảng):
-- model_connections_read không đổi.
