-- 资源外部身份必须包含 integration_id。
--
-- 051 建立的唯一约束是 (connector_id, resource_type, external_id)。但中间件
-- 集成上报的 external_id 只携带库内坐标（schema/<name>、table/<schema>/<name>），
-- 不含协议与端口。同一连接器上挂两个数据库集成时，只要 schema 或表重名，后同步
-- 的集成就会通过 ON CONFLICT 直接改写前一集成资源的 integration_id，把资源静默
-- 抢走（例如 PostgreSQL 的 schema/demo 被 MySQL 集成覆盖）。
--
-- 修复分两步：先把被劫持的存量行按 metadata.protocol 拨回正确的集成，再把一个
-- 约束拆成两个部分唯一索引——原生资源（integration_id IS NULL）与集成资源
-- （integration_id IS NOT NULL）各自独立。
--
-- 之所以用两个部分索引而不是 NULLS NOT DISTINCT：
--   1. NULLS NOT DISTINCT 需要 PostgreSQL 15+，而本项目支持更低的版本；
--   2. 部分索引让 ON CONFLICT 可以按「原生 / 集成」分别推断冲突目标，
--      写错谓词会在运行期立刻报错，而不是静默退化成全表唯一。
BEGIN;

-- 存量修复：连接器在 database_* 资源的 metadata 里写了 protocol，可以用它把
-- 被跨集成改写的行拨回去。旧约束保证同一 (connector, type, external_id) 只有
-- 一行，因此本 UPDATE 不会制造重复行。
--
-- 只在「该连接器上该协议只有一个集成」时才修复：同协议多实例时 external_id
-- 本身无法区分来源，猜测归属会把资源指到错误的实例上，宁可留给下一次资源
-- 同步按真实上报重建。
UPDATE resources res
SET integration_id = matched.id, updated_at = now()
FROM (
  SELECT ig.id, ig.connector_id, ig.protocol
  FROM integrations ig
  WHERE (
    SELECT count(*) FROM integrations other
    WHERE other.connector_id = ig.connector_id AND other.protocol = ig.protocol
  ) = 1
) matched
WHERE res.connector_id = matched.connector_id
  AND res.integration_id IS DISTINCT FROM matched.id
  AND res.resource_type IN ('database_instance', 'database_schema', 'database_table')
  AND res.metadata->>'protocol' = matched.protocol;

ALTER TABLE resources
  DROP CONSTRAINT IF EXISTS resources_connector_id_resource_type_external_id_key;

CREATE UNIQUE INDEX IF NOT EXISTS uq_resources_native_identity
  ON resources (connector_id, resource_type, external_id)
  WHERE integration_id IS NULL;

CREATE UNIQUE INDEX IF NOT EXISTS uq_resources_integration_identity
  ON resources (connector_id, resource_type, external_id, integration_id)
  WHERE integration_id IS NOT NULL;

COMMIT;
