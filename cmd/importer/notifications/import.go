package notifications

import _ "embed"

//go:embed preferences.sql
var InsertSQL string

//go:embed push_source.sql
var PushSourceSQL string

//go:embed push.sql
var PushWriteSQL string

//go:embed audit_source.sql
var AuditSourceSQL string

//go:embed audit_prepare.sql
var AuditPrepareSQL string

//go:embed audit.sql
var AuditWriteSQL string

//go:embed config_source.sql
var ConfigSourceSQL string

//go:embed config_write.sql
var ConfigWriteSQL string

//go:embed partition_source.sql
var PartitionSourceSQL string

//go:embed partitions.sql
var PreparePartitionsSQL string
