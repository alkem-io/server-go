/*
 * core.c -- the graph evaluator core, stage 1 (clean room), compact.
 *
 * One definition and one answer loop. A call is a stream of (subject, target, privilege)
 * questions over one snapshot: the producers (check, slice, candidates, holders, carrier) only supply questions and
 * read verdicts. The rule program (type and kind level rows) is built once per connection; every instance datum
 * (entities, facts, credentials, entity overrides, resource-bound allowed-role rows) is read per call, set-wise, by
 * exact keys. It names no label of any vocabulary: the only strings it compares are the language's own keywords.
 */
/* ---- the supplied PostgreSQL plumbing (pg_plumbing.h v1, sha256 4d0b782c...), inlined verbatim: one source file */
#ifndef GRAPH_PG_PLUMBING_H
#define GRAPH_PG_PLUMBING_H

#include "postgres.h"
#include "fmgr.h"
#include "funcapi.h"
#include "access/genam.h"
#include "access/htup_details.h"
#include "access/relscan.h"
#include "access/skey.h"
#include "access/table.h"
#include "catalog/namespace.h"
#include "catalog/pg_am_d.h"
#include "catalog/pg_enum.h"
#include "catalog/pg_type_d.h"
#include "miscadmin.h"
#include "nodes/pg_list.h"
#include "utils/array.h"
#include "utils/builtins.h"
#include "utils/fmgroids.h"
#include "utils/lsyscache.h"
#include "utils/memutils.h"
#include "utils/rel.h"
#include "utils/snapmgr.h"
#include "utils/syscache.h"
#include "utils/uuid.h"

#define AZ_POLL() (INTERRUPTS_PENDING_CONDITION() ? ProcessInterrupts() : (void) 0)
#define each(cell, list) /* foreach, with the check in its condition */ \
    for (ForEachState cell##__state = {(list), 0}; \
         (AZ_POLL(), cell##__state.i < list_length(cell##__state.l)) ? \
         (cell = list_nth_cell(cell##__state.l, cell##__state.i), true) : (cell = NULL, false); \
         cell##__state.i++)
#define each_for(init, cond, step) for (init; (AZ_POLL(), (cond)); step)
#define each_while(cond) while ((AZ_POLL(), (cond)))
#define fixed_for(i, n, max) for (int i##__end = Min((n), (max)), i = 0; i < i##__end; i++)

static inline ReturnSetInfo *
graph_check_result(FunctionCallInfo fcinfo)
{
    ReturnSetInfo *rsi = (ReturnSetInfo *) fcinfo->resultinfo;

    if (PG_ARGISNULL(0) || PG_ARGISNULL(1))
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE),
                        errmsg("authorization subject and demands are required")));
    if (PG_ARGISNULL(2))
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE), errmsg("authorization proof mode is required")));
    InitMaterializedSRF(fcinfo, 0);
    if (rsi->setDesc->natts != 4)
        elog(ERROR, "authorization result row must have four columns");

    return rsi;
}

static inline MemoryContext
graph_work_context(void)
{
    return AllocSetContextCreate(CurrentMemoryContext, "graph evaluator call",
                                 ALLOCSET_DEFAULT_SIZES);
}

static inline Snapshot
graph_statement_snapshot(void)
{
    return GetActiveSnapshot();
}

static inline void
graph_check_stack(void)
{
    check_stack_depth();
}

static inline Relation
graph_open_relation(const char *schema, const char *table)
{
    Oid relid = get_relname_relid(table, get_namespace_oid(schema, false));

    if (!OidIsValid(relid))
        ereport(ERROR, (errcode(ERRCODE_UNDEFINED_TABLE),
                        errmsg("authorization input table %s.%s is absent", schema, table)));

    return table_open(relid, AccessShareLock);
}

static inline AttrNumber
graph_column(Relation relation, const char *column)
{
    AttrNumber number = get_attnum(RelationGetRelid(relation), column);

    if (number <= 0)
        ereport(ERROR, (errcode(ERRCODE_UNDEFINED_COLUMN),
                        errmsg("authorization input column %s.%s is absent",
                               RelationGetRelationName(relation), column)));

    return number;
}

static inline Datum
graph_field(Relation relation, HeapTuple row, AttrNumber column, bool *isnull)
{
    return heap_getattr(row, column, RelationGetDescr(relation), isnull);
}

static inline char *
graph_enum_label(Oid value)
{
    HeapTuple row = SearchSysCache1(ENUMOID, ObjectIdGetDatum(value));
    char *label;

    if (!HeapTupleIsValid(row))
        elog(ERROR, "cache lookup failed for enum value %u", value);
    label = pstrdup(NameStr(((Form_pg_enum) GETSTRUCT(row))->enumlabel));
    ReleaseSysCache(row);

    return label;
}

static inline Oid
graph_btree_prefix(Relation relation, int width, const AttrNumber *columns)
{
    ListCell *cell;

    if (width <= 0 || width > INDEX_MAX_KEYS)
        elog(ERROR, "invalid authorization index key width %d", width);

    each(cell, RelationGetIndexList(relation)) {
        Relation index = index_open(lfirst_oid(cell), AccessShareLock);
        bool matches = index->rd_rel->relam == BTREE_AM_OID &&
            index->rd_index->indisvalid && index->rd_index->indisready &&
            index->rd_index->indnkeyatts >= width &&
            RelationGetIndexPredicate(index) == NIL;
        Oid index_id = RelationGetRelid(index);

        each_for(int i = 0, matches && i < width, i++)
            matches = index->rd_index->indkey.values[i] == columns[i];

        index_close(index, NoLock);
        if (matches)
            return index_id;
    }

    ereport(ERROR, (errcode(ERRCODE_UNDEFINED_OBJECT),
                    errmsg("authorization input %s has no index on its lookup key",
                           RelationGetRelationName(relation))));
    return InvalidOid;
}

static inline void
graph_equality_key(ScanKey key, Relation relation, AttrNumber column, int flags, Datum value)
{
    Form_pg_attribute attribute = TupleDescAttr(RelationGetDescr(relation), column - 1);
    Oid type = getBaseType(attribute->atttypid);
    Oid equality;

    switch (type) {
        case UUIDOID: equality = F_UUID_EQ; break;
        case TEXTOID: equality = F_TEXTEQ; break;
        case INT8OID: equality = F_INT8EQ; break;
        case BOOLOID: equality = F_BOOLEQ; break;
        default:
            if (!type_is_enum(type))
                elog(ERROR, "unsupported authorization key type %u", type);
            equality = F_ENUM_EQ;
            break;
    }

    ScanKeyEntryInitialize(key, flags, column, BTEqualStrategyNumber, InvalidOid,
                           attribute->attcollation, equality, value);
}

static inline SysScanDesc
graph_scan_begin(Relation relation, Oid index, Snapshot snapshot, int width, ScanKey keys)
{
    SysScanDesc scan = systable_beginscan(relation, index, true, snapshot, width, keys);

    if (unlikely(!scan->iscan)) {
        systable_endscan(scan);
        ereport(ERROR, (errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
                        errmsg("authorization cannot run without its indexes")));
    }
    return scan;
}

static inline HeapTuple
graph_scan_next(SysScanDesc scan)
{
    CHECK_FOR_INTERRUPTS();
    return systable_getnext(scan);
}

#endif
/* ---- end of the supplied plumbing */

#include "access/xact.h"
#include "executor/spi.h"
#include "parser/parse_func.h"
#include "common/hashfn.h"
#include "nodes/bitmapset.h"
#include "portability/instr_time.h"
#include "utils/catcache.h"
#include "utils/inval.h"
#include "utils/timestamp.h"
#include "utils/tuplestore.h"
#include "utils/typcache.h"

PG_MODULE_MAGIC;

/* ------------------------------------------------------------------------------------------------ basic types */

typedef enum tv { TV_F, TV_T, TV_P } tv;   /* false, true, pending: a wished datum is not read yet */
#define ANYW (-1)                           /* answer-test witness: any criterion */

typedef struct GNode GNode;
typedef struct NodeList { int n, cap; GNode **v; } NodeList;
typedef struct Rule Rule;
typedef struct RuleList { int n; Rule **v; } RuleList;

enum { NS_NEW, NS_WISH, NS_OK, NS_MISSING };
struct GNode
{
    pg_uuid_t id, parent_id, creator_id;
    int32 no, kind;             /* kind: interned label, -1 none */
    int16 type;
    uint8 st, spec_st, inst_ok, inst_wish;
    bool root, live, inst_ans;
    uint32 mark, clos;
    int32 msubj;                /* the subject whose results the node's memo cells hold (0: none yet) */
    uint64 *mem;                /* 2-bit memo cells, layout Frame.moff */
    GNode *parent;
    NodeList **paths;           /* per edge: the path's endpoints (actor independent) */
    int32 *facts;               /* per fact: its readable value, -1 absent, FACT_WISHED, FACT_UNREAD */
    RuleList *rows[3];          /* its entity overrides: grants, inheritance, implications (read per call) */
};

typedef struct Key { int32 n, t, a, b; } Key;
typedef struct Ent { Key key; char status; uint8 st; int32 i; void *p; } Ent;
enum { ST_NONE, ST_WISH, ST_BUSY, ST_F, ST_T, ST_OK };

/* data (actor independent, except credentials keyed by their holder) and memo operations (per subject) */
enum { D_NODE = 1, D_SPEC, D_INST, D_FACT, D_CRED, D_CAR, D_CHILD, D_KIDS, D_REF, D_CSTEP, D_HOLD, D_RANGE, D_ASK, D_SUBJ };
enum { M_ANS = 1, M_DOWN, M_INH, M_CRIT, M_COND, M_CONDNA, M_HELD, M_EDGES, M_CYC, M_REACH, M_RIN, M_FEWA, M_ANCH };
#define MT(op, s) ((op) | ((s) << 5))

static inline uint32
key_hash(Key k)
{
    return hash_combine(hash_combine(murmurhash32(k.n), murmurhash32(k.t)),
                        hash_combine(murmurhash32(k.a), murmurhash32(k.b)));
}
#define SH_PREFIX kv
#define SH_ELEMENT_TYPE Ent
#define SH_KEY_TYPE Key
#define SH_KEY key
#define SH_HASH_KEY(tb, k) key_hash(k)
#define SH_EQUAL(tb, x, y) ((x).n == (y).n && (x).t == (y).t && (x).a == (y).a && (x).b == (y).b)
#define SH_SCOPE static inline
#define SH_DECLARE
#define SH_DEFINE
#include "lib/simplehash.h"

typedef struct NodeEnt { pg_uuid_t key; char status; GNode *node; } NodeEnt;
#define SH_PREFIX nt
#define SH_ELEMENT_TYPE NodeEnt
#define SH_KEY_TYPE pg_uuid_t
#define SH_KEY key
#define SH_HASH_KEY(tb, k) hash_bytes((k).data, UUID_LEN)
#define SH_EQUAL(tb, x, y) (memcmp((x).data, (y).data, UUID_LEN) == 0)
#define SH_SCOPE static inline
#define SH_DECLARE
#define SH_DEFINE
#include "lib/simplehash.h"

/* a UUID set (the delegation mask's resources): 17-byte entries */
typedef struct UsetEnt { pg_uuid_t key; char status; } UsetEnt;
#define SH_PREFIX uset
#define SH_ELEMENT_TYPE UsetEnt
#define SH_KEY_TYPE pg_uuid_t
#define SH_KEY key
#define SH_HASH_KEY(tb, k) hash_bytes((k).data, UUID_LEN)
#define SH_EQUAL(tb, x, y) (memcmp((x).data, (y).data, UUID_LEN) == 0)
#define SH_SCOPE static inline
#define SH_DECLARE
#define SH_DEFINE
#include "lib/simplehash.h"

typedef struct StrEnt { const char *key; char status; int32 id; } StrEnt;
#define SH_PREFIX strt
#define SH_ELEMENT_TYPE StrEnt
#define SH_KEY_TYPE const char *
#define SH_KEY key
#define SH_HASH_KEY(tb, k) hash_bytes((const unsigned char *) (k), strlen(k))
#define SH_EQUAL(tb, x, y) (strcmp((x), (y)) == 0)
#define SH_SCOPE static inline
#define SH_DECLARE
#define SH_DEFINE
#include "lib/simplehash.h"

/* ------------------------------------------------------------------------------------------------ program types */

enum { SM_HELD, SM_IDENT, SM_AUD };
enum { MO_NONE, MO_SELF, MO_EXACT, MO_EDGE, MO_ANY };
enum { WH_FACT, WH_TYPE, WH_KIND, WH_ANSWER };
enum { PL_SELF, PL_EXACT, PL_EDGE };
enum { SK_PARENT, SK_CREATOR, SK_REFERENCE, SK_CREDENTIAL };
enum { PK_EACH, PK_NEAREST, PK_TOPMOST, PK_TERMINAL };
enum { RK_GRANT, RK_INH, RK_IMPL };

typedef struct Pred { int place, what, edge, fact, nvals, cost, res; int32 *vals; } Pred;
typedef struct CGroup { int idx, npred, cost; bool has_answer; Pred **pred; } CGroup;
typedef struct Crit
{
    int idx, sm, mode, rel, aud, edge, rtype, nreq, cost, cost_rev, res, anchor;  /* anchor: walk-back type, -1 none */
    bool indep;                 /* holds or fails alike at every node */
    CGroup *cond;
    struct Crit **req;
    int64 id;
} Crit;
/* one shape for grant, inheritance, implication and eligibility rows */
struct Rule
{
    int ttype, priv, edge, source, stype, cost, cost_rev;   /* cost_rev: the class with many open nodes */
    int32 tkind, skind;
    bool cascade;
    GNode *tid;                 /* an entity override's target (per call) */
    Crit *c;
    CGroup *cond;
    Bitmapset *excl;            /* inheritance: privileges kept from crossing */
    int64 id;
};
typedef struct Step
{
    int kind, pick, crole, ctype, ptype;
    bool fwd, repeat, incl;
    int32 refrole;
    CGroup *ocond, *wcond;
} Step;
typedef struct Variant { int nsteps; Step *steps; } Variant;
typedef struct EdgeProg { int nvar, anchor_type; Variant *var; bool ancestral, chain, single, plain_parent, invertible, fwd_cred; } EdgeProg;
typedef struct Car { int htype; bool acts_for, prole_null, ptypes_null, bound; Bitmapset *prole, *ptypes; } Car;
typedef struct CarList { int n, cap; Car *v; } CarList;
typedef struct FactDef { bool declared; int32 def; } FactDef;
typedef struct EnumMap { Oid typid; int n; Oid *oid; char **label; Oid *soid; int16 *spos; } EnumMap;

/* ------------------------------------------------------------------------------------------------ inputs */

enum { I_ENTITY, I_FACT, I_FACTTYPE, I_REF, I_CRED, I_CAR, I_ETC, I_LIFE, I_GRANT, I_INH, I_IMPL, I_ELIG, I_CRIT,
       I_CREQ, I_PRED, I_STEP, I_HIER, N_IN };
#define MAXC 15
enum { E_ID = 1, E_TYPE, E_PARENT, E_CREATOR };
enum { FA_ENTITY = 1, FA_FACT, FA_VALUE };
enum { FT_FACT = 1, FT_TYPE, FT_DEFAULT };
enum { RF_OWNER = 1, RF_ROLE, RF_TARGET };
enum { C_ACTOR = 1, C_ROLE, C_RESOURCE, C_EXPIRES, C_ATYPE, C_RTYPE };
enum { CA_RTYPE = 1, CA_RID, CA_ROLE, CA_ATYPE, CA_ACTSFOR, CA_PROLES, CA_PTYPES };
enum { TC_TYPE = 1, TC_SPEC, TC_PCAP, TC_LK, TC_ISACT, TC_PUB, TC_AUD, TC_PROLES, TC_KAUD, TC_CEIL, TC_KCOL, TC_SCOL };
enum { LS_KIND = 1, LS_STATE, LS_PRINCIPAL };
enum { H_PARENT = 1, H_CHILD };
enum { RR_TTYPE = 1, RR_TKIND, RR_TID, RR_COND, RR_A, RR_B, RR_C, RR_ID };     /* the three rule tables, one shape */
enum { EL_STYPE = 1, EL_SKIND, EL_TTYPE, EL_TKIND, EL_CRIT };
enum { CR_ID = 1, CR_SM, CR_REL, CR_AUD, CR_MODE, CR_RES, CR_EDGE, CR_RTYPE, CR_COND };
enum { RQ_CRIT = 1, RQ_REQ };
enum { PR_ID = 1, PR_GROUP, PR_NODE, PR_RES, PR_EDGE, PR_FACT, PR_VALUES };
enum { ST_REL = 1, ST_VAR, ST_ORD, ST_KIND, ST_DIR, ST_PICK, ST_REPEAT, ST_INCL, ST_REFROLE, ST_CROLE, ST_CTYPE,
       ST_PTYPE, ST_OCOND, ST_WCOND };
enum { SP_ID = 1, SP_KIND, SP_STATUS };   /* a type's specialization table */

typedef struct InDesc { const char *table; const char *col[MAXC]; int8 ix[4][4]; } InDesc;
static const InDesc D[N_IN] = {
    [I_ENTITY] = {"entity", {[E_ID] = "id", [E_TYPE] = "entity_type", [E_PARENT] = "parent_id",
                             [E_CREATOR] = "created_by"}, {{E_ID}, {E_TYPE, E_PARENT, E_ID}, {E_PARENT}}},
    [I_FACT] = {"entity_fact", {[FA_ENTITY] = "entity_id", [FA_FACT] = "fact_id", [FA_VALUE] = "value"},
                {{FA_ENTITY, FA_FACT}}},
    [I_FACTTYPE] = {"fact_type", {[FT_FACT] = "fact_id", [FT_TYPE] = "entity_type", [FT_DEFAULT] = "default_value"},
                    {{FT_FACT, FT_TYPE}}},
    [I_REF] = {"entity_reference", {[RF_OWNER] = "owner_entity_id", [RF_ROLE] = "role",
                                    [RF_TARGET] = "target_entity_id"}, {{RF_OWNER, RF_ROLE}, {RF_TARGET, RF_ROLE}}},
    [I_CRED] = {"credential", {[C_ACTOR] = "actor_id", [C_ROLE] = "role", [C_RESOURCE] = "resource_id",
                               [C_EXPIRES] = "expires_at", [C_ATYPE] = "actor_type", [C_RTYPE] = "resource_type"},
                {{C_ACTOR, C_ROLE, C_RESOURCE}, {C_RESOURCE, C_ROLE, C_ATYPE}, {C_ACTOR, C_ROLE, C_RTYPE}}},
    [I_CAR] = {"credential_allowed_role", {[CA_RTYPE] = "resource_type", [CA_RID] = "resource_id",
               [CA_ROLE] = "role", [CA_ATYPE] = "actor_type", [CA_ACTSFOR] = "acts_for",
               [CA_PROLES] = "principal_roles", [CA_PTYPES] = "parent_types"}, {{CA_RTYPE, CA_ROLE, CA_RID}}},
    [I_ETC] = {"entity_type_config", {[TC_TYPE] = "entity_type", [TC_SPEC] = "specialization_table",
               [TC_PCAP] = "principal_capable", [TC_LK] = "lifecycle_kind", [TC_ISACT] = "is_actor",
               [TC_PUB] = "authz_public_annotation", [TC_AUD] = "authz_audiences",
               [TC_PROLES] = "authz_principal_roles", [TC_KAUD] = "authz_kind_audiences",
               [TC_CEIL] = "privilege_ceiling", [TC_KCOL] = "authz_kind_column", [TC_SCOL] = "authz_status_column"},
               {{TC_TYPE}}},
    [I_LIFE] = {"lifecycle_state", {[LS_KIND] = "kind", [LS_STATE] = "state", [LS_PRINCIPAL] = "principal"},
                {{LS_KIND, LS_STATE}}},
    [I_HIER] = {"entity_type_allowed_hierarchy", {[H_PARENT] = "parent_type", [H_CHILD] = "child_type"},
                {{H_PARENT, H_CHILD}}},
    [I_GRANT] = {"grant_rule", {[RR_TTYPE] = "target_type", [RR_TKIND] = "target_kind", [RR_TID] = "target_id",
                 [RR_COND] = "condition", [RR_A] = "criterion", [RR_B] = "privilege", [RR_C] = "cascade", [RR_ID] = "id"}, {{RR_TID}}},
    [I_INH] = {"inheritance", {[RR_TTYPE] = "target_type", [RR_TKIND] = "target_kind", [RR_TID] = "target_id",
               [RR_COND] = "condition", [RR_A] = "edge", [RR_B] = "excluded"}, {{RR_TID}}},
    [I_IMPL] = {"implication", {[RR_TTYPE] = "target_type", [RR_TKIND] = "target_kind", [RR_TID] = "target_id",
                [RR_COND] = "condition", [RR_A] = "source", [RR_B] = "output", [RR_ID] = "id"}, {{RR_TID}}},
    [I_ELIG] = {"eligibility_rule", {[EL_STYPE] = "subject_type", [EL_SKIND] = "subject_kind",
                [EL_TTYPE] = "target_type", [EL_TKIND] = "target_kind", [EL_CRIT] = "criterion"}, {{EL_TTYPE}}},
    [I_CRIT] = {"criterion", {[CR_ID] = "id", [CR_SM] = "subject_match", [CR_REL] = "relation", [CR_AUD] = "audience",
                [CR_MODE] = "mode", [CR_RES] = "resource", [CR_EDGE] = "edge", [CR_RTYPE] = "resource_type",
                [CR_COND] = "condition"}, {{CR_ID}}},
    [I_CREQ] = {"criterion_requirement", {[RQ_CRIT] = "criterion", [RQ_REQ] = "required"}, {{RQ_CRIT}}},
    [I_PRED] = {"predicate", {[PR_ID] = "id", [PR_GROUP] = "group_id", [PR_NODE] = "node", [PR_RES] = "resource",
                [PR_EDGE] = "edge", [PR_FACT] = "fact", [PR_VALUES] = "values"}, {{PR_ID}}},
    [I_STEP] = {"authz_path_step", {[ST_REL] = "relation", [ST_VAR] = "variant", [ST_ORD] = "ordinal",
                [ST_KIND] = "kind", [ST_DIR] = "direction", [ST_PICK] = "pick", [ST_REPEAT] = "repeat",
                [ST_INCL] = "include_origin", [ST_REFROLE] = "reference_role", [ST_CROLE] = "credential_role",
                [ST_CTYPE] = "candidate_type", [ST_PTYPE] = "parent_type", [ST_OCOND] = "origin_condition",
                [ST_WCOND] = "while_condition"}, {{ST_REL, ST_VAR, ST_ORD}}},
};

/* the catalog guard (SCHEMA-GUARD-CONTRACT): the base type of every column the core reads */
static const char *const DT[N_IN][MAXC] = {
    [I_ENTITY] = {[E_ID] = "uuid", [E_TYPE] = "authz_entity_type", [E_PARENT] = "uuid", [E_CREATOR] = "uuid"},
    [I_FACT] = {[FA_ENTITY] = "uuid", [FA_FACT] = "authz_fact_name", [FA_VALUE] = "authz_scalar"},
    [I_FACTTYPE] = {[FT_FACT] = "authz_fact_name", [FT_TYPE] = "authz_entity_type", [FT_DEFAULT] = "authz_scalar"},
    [I_REF] = {[RF_OWNER] = "uuid", [RF_ROLE] = "text", [RF_TARGET] = "uuid"},
    [I_CRED] = {[C_ACTOR] = "uuid", [C_ROLE] = "authz_relation", [C_RESOURCE] = "uuid",
                [C_EXPIRES] = "timestamp with time zone", [C_ATYPE] = "authz_entity_type", [C_RTYPE] = "authz_entity_type"},
    [I_CAR] = {[CA_RTYPE] = "authz_entity_type", [CA_RID] = "uuid", [CA_ROLE] = "authz_relation",
               [CA_ATYPE] = "authz_actor_selector", [CA_ACTSFOR] = "boolean", [CA_PROLES] = "authz_relation[]",
               [CA_PTYPES] = "authz_entity_type[]"},
    [I_ETC] = {[TC_TYPE] = "authz_entity_type", [TC_SPEC] = "text", [TC_PCAP] = "boolean",
               [TC_LK] = "authz_lifecycle_machine", [TC_ISACT] = "boolean", [TC_PUB] = "authz_privilege",
               [TC_AUD] = "authz_audience[]", [TC_PROLES] = "authz_relation[]", [TC_KAUD] = "authz_kind_audience[]",
               [TC_CEIL] = "authz_privilege[]", [TC_KCOL] = "text", [TC_SCOL] = "text"},
    [I_LIFE] = {[LS_KIND] = "authz_lifecycle_machine", [LS_STATE] = "text", [LS_PRINCIPAL] = "boolean"},
    [I_HIER] = {[H_PARENT] = "authz_entity_type", [H_CHILD] = "authz_entity_type"},
    [I_GRANT] = {[RR_TTYPE] = "authz_entity_type", [RR_TKIND] = "authz_entity_kind", [RR_TID] = "uuid",
                 [RR_COND] = "bigint", [RR_A] = "bigint", [RR_B] = "authz_privilege", [RR_C] = "boolean", [RR_ID] = "bigint"},
    [I_INH] = {[RR_TTYPE] = "authz_entity_type", [RR_TKIND] = "authz_entity_kind", [RR_TID] = "uuid",
               [RR_COND] = "bigint", [RR_A] = "authz_edge_name", [RR_B] = "authz_privilege[]"},
    [I_IMPL] = {[RR_TTYPE] = "authz_entity_type", [RR_TKIND] = "authz_entity_kind", [RR_TID] = "uuid",
                [RR_COND] = "bigint", [RR_A] = "authz_privilege", [RR_B] = "authz_privilege", [RR_ID] = "bigint"},
    [I_ELIG] = {[EL_STYPE] = "authz_entity_type", [EL_SKIND] = "authz_entity_kind", [EL_TTYPE] = "authz_entity_type",
                [EL_TKIND] = "authz_entity_kind", [EL_CRIT] = "bigint"},
    [I_CRIT] = {[CR_ID] = "bigint", [CR_SM] = "authz_subject_match", [CR_REL] = "authz_relation",
                [CR_AUD] = "authz_audience", [CR_MODE] = "authz_resource_mode", [CR_RES] = "uuid",
                [CR_EDGE] = "authz_edge_name", [CR_RTYPE] = "authz_entity_type", [CR_COND] = "bigint"},
    [I_CREQ] = {[RQ_CRIT] = "bigint", [RQ_REQ] = "bigint"},
    [I_PRED] = {[PR_ID] = "bigint", [PR_GROUP] = "bigint", [PR_NODE] = "authz_resource_mode", [PR_RES] = "uuid",
                [PR_EDGE] = "authz_edge_name", [PR_FACT] = "text", [PR_VALUES] = "authz_scalar[]"},
    [I_STEP] = {[ST_REL] = "authz_edge_name", [ST_VAR] = "smallint", [ST_ORD] = "smallint",
                [ST_KIND] = "authz_path_step_kind", [ST_DIR] = "authz_path_direction", [ST_PICK] = "authz_path_pick",
                [ST_REPEAT] = "boolean", [ST_INCL] = "boolean", [ST_REFROLE] = "text", [ST_CROLE] = "authz_relation",
                [ST_CTYPE] = "authz_entity_type", [ST_PTYPE] = "authz_entity_type", [ST_OCOND] = "bigint",
                [ST_WCOND] = "bigint"},
};
/* the composites decoded or produced: fields by position (name, base type); NULL ends; all match exactly */
typedef struct GComp { const char *type; const char *f[8][2]; } GComp;
static const GComp GC[] = {
    {"authz_subject", {{"actor", "uuid"}, {"live", "boolean"}, {"audiences", "authz_audience[]"},
                              {"mask", "authz_delegation_mask"}}},
    {"authz_delegation_mask", {{"all_privileges", "boolean"}, {"privileges", "authz_privilege[]"},
                                      {"resources", "uuid[]"}, {"reveal_performer", "boolean"}}},
    {"authz_demand", {{"target", "uuid"}, {"privilege", "authz_privilege"}}},
    {"authz_decision", {{"target", "uuid"}, {"privilege", "authz_privilege"}, {"allowed", "boolean"},
                              {"proofs", "authz_proof[]"}}},
    {"authz_carrier", {{"kind", "authz_entity_kind"}, {"live", "boolean"}}},
    {"authz_proof", {{"grant_id", "bigint"}, {"criterion", "bigint"}, {"origin", "uuid"},
                            {"privilege", "authz_privilege"}, {"path", "uuid[]"}, {"base_privilege", "authz_privilege"},
                            {"implication_id", "bigint"}}},
    {"authz_scalar", {{"kind", "authz_value_kind"}, {"boolean_value", "boolean"}, {"number_value", "numeric"},
                             {"string_value", "text"}}},
    {"authz_actor_selector", {{"mode", "authz_actor_match"}, {"entity_type", "authz_entity_type"}}},
    {"authz_kind_audience", {{"kind", "authz_entity_kind"}, {"audiences", "authz_audience[]"}}},
};
#define N_GC ((int) lengthof(GC))

/* a bound relation: columns and indexes with the program, the open handle and the census per call */
typedef struct Input { const char *name; Oid relid; AttrNumber col[MAXC]; Oid ix[4]; Relation rel; int64 scans, rows; } Input;

typedef struct TypeCfg
{
    bool pcap, is_actor, has_lk, ceil_null, aud_null, risky, inh_ans;
    int pub;                    /* the public annotation's privilege, -1 none */
    Oid lk, kind_out, status_out;
    Bitmapset *proles, *ceil, *aud;
    int nkaud;
    int32 *kaud_kind;
    Bitmapset **kaud_set;
    Input spec;                 /* the specialization table carrying the kind or status column, relid 0 = none */
    RuleList inh, elig;
} TypeCfg;

typedef struct Subj
{
    GNode *actor, *indep;       /* indep: holder of the node-independent results */
    uint8 *exist, *possible, *reverse;  /* per (role + 1, type + 1): existence, Held possible, walk back pays; 0 = not asked */
    uint8 *walk;                /* per criterion: walked back (0 not asked, 1 no, 2 yes) */
    RuleList **lgr;             /* per (type, privilege): the type-level grants whose criterion can match the subject */
    bool live, probe, soft, refused, own_edges, active, seen;  /* seen: in the closure prefix of this phase */
    bool mask, mask_all, mask_res_null;
    Bitmapset *aud, *mask_privs;
    struct uset_hash *mask_set; /* the mask's resources, by UUID: one keyed insert each, membership in O(1) */
} Subj;

typedef struct Q { int s; GNode *n; int p; Oid poid; uint8 st; } Q;
typedef struct Wl { int n, cap; Key *k; } Wl;

typedef struct Proof
{
    const Rule *grant, *implication;
    const GNode *node;
    const struct Proof *source;
    int depth;
} Proof;
typedef struct BaseProof { List *bag; uint8 state; } BaseProof;
typedef struct Proofs
{
    kv_hash *down;               /* complete cascading proof bags by (node, privilege) */
    List *bag, **answers;
    GNode *base_target;
    BaseProof *base;
} Proofs;

/* The frame. The part above `percall` is the PROGRAM, built once per connection into its own context (rule and
 * declaration rows change only through migration or seed, before Core restarts). It holds no
 * pointer into a call. The part below is cleared at every call. */
typedef struct Frame
{
    MemoryContext pcx;
    bool built, prog;
    Input in[N_IN];
    EnumMap e_type, e_kind, e_priv, e_rel, e_crole, e_edge, e_fact, e_aud;
    AttrNumber sc_bool, sc_num, sc_str;
    TupleDesc sc_desc;
    int32 *type_txt, *kind_code;
    Oid *rel_crole;             /* per relation: its credential-role enum value */
    int *crole_rel;             /* per credential-role enum index: its relation */
    strt_hash *st;
    char **strs;
    int nstrs, capstrs;
    kv_hash *kp;                /* criteria and groups by id, lifecycle states */
    pg_uuid_t *pid;             /* the entities the program names, resolved per call */
    int npid, cappid;
    TypeCfg *types;
    EdgeProg **edges;
    CGroup **groups;
    int ncrit, ngroup;
    RuleList *grants, *impls;   /* type-level rows per (type, privilege), in cost order */
    FactDef *fdef;              /* per (fact, type) */
    CarList *cars;              /* type-level allowed-role rows per (type, relation) */
    Bitmapset **hkids;          /* per type: the child types entity_type_allowed_hierarchy allows (the subtree walk) */
    int16 *swin;                /* per (type, relation, holder type): the type-level winner's index, -1 none,
                                 * -2 the parent type decides (computed per resource) */
    Bitmapset **slend;          /* per (type, relation): the principal-capable types a type-level winner lends a
                                 * role to, or that a parent type decides */
    int *ans_exact, nans_exact, *ans_edges, nans_edges;
    bool q8, q18, cycle_risk, parent_closure;
    int moff[M_ANCH + 2], mwords;
    uint32 typhash[16];         /* the TYPEOID cache hash of every type the program binds */
    Oid crel[16];               /* the relations of the guarded composites (invalidation watch) */
    int ntyphash;   /* the memo cells of a node per operation (M_ANS..M_HELD) */
    Size built_bytes;
    double us_build;

    char percall;               /* ---- per call ---- */
    MemoryContext cx;
    Snapshot snap;
    TimestampTz now;            /* the clock of every expiry: statement start, or transaction start in a read-write transaction */
    instr_time t0;
    kv_hash *kd, *km;           /* data and memo */
    nt_hash *nt;
    strt_hash *st2;
    char **strs2;
    int nstrs2, capstrs2;
    GNode **nodes, **pn;
    int nnodes, capnodes;
    Wl q;                       /* the pending keys */
    Subj *subj, *S;             /* subjects 1..nsubj; S the current one */
    int nsubj, capsubj, s, first_subj;
    bool by_anchor, final, inst_cycle;
    int n_targets;              /* distinct open targets of the call (a slice: its visit budget) */
    uint64 tent;
    uint32 phase, stamp;
    NodeList clos;              /* the validation closure of the current phase */
    int clos_from, cyc_from;    /* its prefix complete for the active subjects (closure pass, cycle check) */
    bool risk_seen;             /* inst_cycle when the prefix was last reset */
    Bitmapset *sm_filter;       /* holders: subject matches that count, NULL = all */
    Bitmapset *sm_grant;        /* holders over candidates: the classes whose GRANTS count (required criteria unfiltered) */
    Proofs *proof;               /* only explicit inspector questions collect proof bags */
    bool holders;               /* holders discovery: refuse an unsupported reached criterion (HOLDERS-CONTRACT 5) */
    Wl asked;                   /* probe: the (resource, role) pairs asked */
    NodeList asked_ident;       /* probe: the nodes an identity criterion compared with */
    int64 n_fetched, n_revisit, n_pass, n_true, n_refused, n_cand;
} Frame;

#define FACT_WISHED (-2)
#define FACT_UNREAD (-3)
#define STR2 (1 << 24)          /* per-call string ids start here */
#define SLICE_FRONT 64          /* the unexpanded prefix nodes a slice round expands together */
#define REV_RATIO 10             /* walk a cross-tree path back only if anchors x REV_RATIO <= open targets (measured) */
#define LEND_OWN_MAX 8         /* lending with many open nodes: up to this many own principals are probed on R */
#define FETCH_CHUNK 8192        /* keys per fetch scan at most (prompt cancel on very large calls) */
#define BY_ANCHOR_NODES 64      /* distinct targets from which cross-tree criteria are driven by the actor's anchors */

/* ------------------------------------------------------------------------------------------------ utilities */

static void
nl_push(NodeList *l, GNode *x)
{
    if (l->n == l->cap)
    {
        l->cap = l->cap ? l->cap * 2 : 8;
        l->v = l->v ? repalloc(l->v, l->cap * sizeof(GNode *)) : palloc(l->cap * sizeof(GNode *));
    }
    l->v[l->n++] = x;
}

static void
nl_add(NodeList *l, GNode *x)
{
    each_for (int i = 0, (i < l->n), (i++))
        if (l->v[i] == x)
            return;
    nl_push(l, x);
}

static void
nl_uniq(Frame *F, NodeList *l)
{
    int j = 0;

    F->stamp++;
    each_for (int i = 0, (i < l->n), (i++))
        if (l->v[i]->mark != F->stamp)
            l->v[j++] = l->v[i], l->v[i]->mark = F->stamp;
    l->n = j;
}

static void
wl_push(Wl *w, Key k)
{
    if (w->n == w->cap)
    {
        w->cap = w->cap ? w->cap * 2 : 16;
        w->k = w->k ? repalloc(w->k, w->cap * sizeof(Key)) : palloc(w->cap * sizeof(Key));
    }
    w->k[w->n++] = k;
}

static Ent *
kput(kv_hash *t, Key k)
{
    bool found;
    Ent *e = kv_insert(t, k, &found);

    if (!found)
        e->st = ST_NONE, e->i = 0, e->p = NULL;
    return e;
}

static inline Ent *
kget(kv_hash *t, int tag, int32 n, int32 a, int32 b)
{
    Key k = {n, tag, a, b};

    return kput(t, k);
}

static int32
intern(Frame *F, const char *s)
{
    bool found;
    StrEnt *e = strt_lookup(F->st, s);
    bool prog = F->prog;
    char ***v = prog ? &F->strs : &F->strs2;
    int *n = prog ? &F->nstrs : &F->nstrs2, *cap = prog ? &F->capstrs : &F->capstrs2;
    MemoryContext cx = prog ? F->pcx : F->cx;

    if (e)
        return e->id;
    if (!prog && (e = strt_lookup(F->st2, s)))
        return e->id;
    if (*n == *cap)
    {
        *cap = *cap ? *cap * 2 : 64;
        *v = *v ? repalloc(*v, *cap * sizeof(char *)) : MemoryContextAlloc(cx, *cap * sizeof(char *));
    }
    (*v)[*n] = MemoryContextStrdup(cx, s);
    e = strt_insert(prog ? F->st : F->st2, (*v)[*n], &found);
    e->id = (prog ? 0 : STR2) + *n;
    return (prog ? 0 : STR2) + (*n)++;
}

static inline const char *
str_of(Frame *F, int32 id)
{
    return id >= STR2 ? F->strs2[id - STR2] : F->strs[id];
}

static void
node_number(Frame *F, GNode *n)
{
    n->no = ++F->nnodes;
    if (F->nnodes >= F->capnodes)
    {
        F->capnodes = Max(64, F->capnodes * 2);
        F->nodes = F->nodes ? repalloc(F->nodes, F->capnodes * sizeof(GNode *))
            : MemoryContextAlloc(F->cx, F->capnodes * sizeof(GNode *));
    }
    F->nodes[n->no] = n;
}

static GNode *
node_get(Frame *F, const pg_uuid_t *id)
{
    bool found;
    NodeEnt *e = nt_insert(F->nt, *id, &found);

    if (!found)
    {
        GNode *n = MemoryContextAllocZero(F->cx, sizeof(GNode));

        n->id = *id;
        n->type = -1;
        n->kind = -1;
        e->node = n;
        node_number(F, n);
    }
    return e->node;
}

static int
u_cmp(const void *a, const void *b)
{
    return memcmp((*(GNode *const *) a)->id.data, (*(GNode *const *) b)->id.data, UUID_LEN);
}

/* an entity the program names: kept as its id, resolved to the call's node on first use */
#define PNODE(F, i) ((F)->pn[i] ? (F)->pn[i] : ((F)->pn[i] = node_get((F), &(F)->pid[i])))

static int
prog_node(Frame *F, const pg_uuid_t *id)
{
    each_for (int i = 0, (i < F->npid), (i++))
        if (memcmp(F->pid[i].data, id->data, UUID_LEN) == 0)
            return i;
    if (F->npid == F->cappid)
    {
        F->cappid = Max(16, F->cappid * 2);
        F->pid = F->pid ? repalloc(F->pid, F->cappid * sizeof(pg_uuid_t)) : palloc(F->cappid * sizeof(pg_uuid_t));
    }
    F->pid[F->npid] = *id;
    return F->npid++;
}

/* ------------------------------------------------------------------------------------------------ enums */

typedef struct EnumRow { float4 so; Oid oid; char *lab; } EnumRow;

static int
enumrow_cmp(const void *a, const void *b)
{
    float4 x = ((const EnumRow *) a)->so, y = ((const EnumRow *) b)->so;

    return x < y ? -1 : x > y;
}

static int
o_cmp(const void *a, const void *b)
{
    Oid x = *(const Oid *) a, y = *(const Oid *) b;

    return x < y ? -1 : x > y;
}

static void
enum_load(EnumMap *m, Oid typid)
{
    CatCList *list = SearchSysCacheList1(ENUMTYPOIDNAME, ObjectIdGetDatum(typid));
    int n = list->n_members;
    EnumRow *r = palloc(Max(n, 1) * sizeof(EnumRow));

    each_for (int i = 0, (i < n), (i++))
    {
        Form_pg_enum f = (Form_pg_enum) GETSTRUCT(&list->members[i]->tuple);

        r[i] = (EnumRow) {f->enumsortorder, f->oid, pstrdup(NameStr(f->enumlabel))};
    }
    ReleaseSysCacheList(list);
    AZ_POLL();
    qsort(r, n, sizeof(EnumRow), enumrow_cmp);
    m->typid = typid;
    m->n = n;
    m->oid = palloc(Max(n, 1) * sizeof(Oid));
    m->label = palloc(Max(n, 1) * sizeof(char *));
    m->soid = palloc(Max(n, 1) * sizeof(Oid));
    m->spos = palloc(Max(n, 1) * sizeof(int16));
    each_for (int i = 0, (i < n), (i++))
        m->oid[i] = m->soid[i] = r[i].oid, m->label[i] = r[i].lab;
    AZ_POLL();
    qsort(m->soid, n, sizeof(Oid), o_cmp);
    each_for (int i = 0, (i < n), (i++))
        each_for (int j = 0, (j < n), (j++))
            if (m->oid[j] == m->soid[i])
                m->spos[i] = j;
}

static int
enum_idx(const EnumMap *m, Oid v)
{
    int lo = 0, hi = m->n - 1;

    each_while (lo <= hi)
    {
        int mid = (lo + hi) / 2;

        if (m->soid[mid] == v)
            return m->spos[mid];
        if (m->soid[mid] < v)
            lo = mid + 1;
        else
            hi = mid - 1;
    }
    return -1;
}

static int
enum_find(const EnumMap *m, const char *label)
{
    each_for (int i = 0, (i < m->n), (i++))
        if (strcmp(m->label[i], label) == 0)
            return i;
    return -1;
}

/* the language's own keywords, read as labels of the language enums */
static bool
kw(Oid v, const char *word)
{
    char *l = graph_enum_label(v);
    bool eq = strcmp(l, word) == 0;

    pfree(l);
    return eq;
}

/* ------------------------------------------------------------------------------------------------ inputs and scans */

typedef struct KS { int col, flags; Datum val; } KS;
#define KS_ISNULL (-1)
#define KS_NOTNULL (-2)
#define KS_GT (-3)

static Input *
inp(Frame *F, int i)
{
    Input *in = &F->in[i];

    if (!in->rel)
        in->rel = table_open(in->relid, AccessShareLock);   /* bound with the program */
    return in;
}

/* bind a relation: its columns and the indexes of its key shapes (at program build) */
/* the base type of a catalog type, by name, without the public schema */
static const char *
type_label(Oid t)
{
    char *l = format_type_be(getBaseType(t));

    return strncmp(l, "public.", 7) == 0 ? l + 7 : l;
}

static void
guard_refuse(const char *rel, const char *col, const char *want, const char *found)
{
    if (!col)
        ereport(ERROR, (errcode(ERRCODE_DATATYPE_MISMATCH), errmsg("authorization catalog mismatch: %s", rel)));
    ereport(ERROR, (errcode(ERRCODE_DATATYPE_MISMATCH), errmsg("authorization catalog mismatch at %s.%s", rel, col),
                    found ? errdetail("Expected %s %s, found %s %s.", col, want, col, found)
                    : errdetail("Expected %s %s, found no column.", col, want)));
}

/* the catalog guard of one relation: each read column found by name with its base type, before any row is read */
static void
guard_relation(const char *table, const char *const *col, const char *const *type)
{
    Oid relid = get_relname_relid(table, get_namespace_oid("public", false));

    if (!OidIsValid(relid))
        guard_refuse(psprintf("relation public.%s is absent", table), NULL, NULL, NULL);
    each_for (int c = 1, (c < MAXC), (c++))
    {
        AttrNumber a;

        if (!col[c] || !type[c])
            continue;
        a = get_attnum(relid, col[c]);
        if (a == InvalidAttrNumber)
            guard_refuse(table, col[c], type[c], NULL);
        if (strcmp(type_label(get_atttype(relid, a)), type[c]) != 0)
            guard_refuse(table, col[c], type[c], type_label(get_atttype(relid, a)));
    }
}

/* the catalog guard of the composites, by position; their relations join the invalidation watch */
static void
guard_composites(Oid *watch)
{
    Oid nsp = get_namespace_oid("public", false);

    each_for (int g = 0, (g < N_GC), (g++))
    {
        Oid typid = GetSysCacheOid2(TYPENAMENSP, Anum_pg_type_oid, CStringGetDatum(GC[g].type), ObjectIdGetDatum(nsp));
        Oid rel = OidIsValid(typid) ? get_typ_typrelid(typid) : InvalidOid;
        TupleDesc td;
        int want = 0;

        if (!OidIsValid(rel))
            guard_refuse(psprintf("composite type public.%s is absent", GC[g].type), NULL, NULL, NULL);
        watch[g] = rel;
        fixed_for(i, 8, 8)
            want += GC[g].f[i][0] != NULL;
        /* ABI composites match exactly: field i is attribute i by name and base type,
         * no added and no dropped attribute; they change only with the one migration and its matching library */
        td = lookup_rowtype_tupdesc(typid, -1);
        each_for (int a = 0, (a < Max(td->natts, want)), (a++))
        {
            Form_pg_attribute att = a < td->natts ? TupleDescAttr(td, a) : NULL;
            char *found;

            if (a < want && att && !att->attisdropped && strcmp(NameStr(att->attname), GC[g].f[a][0]) == 0
                && strcmp(type_label(att->atttypid), GC[g].f[a][1]) == 0)
                continue;
            if (a >= want)
            {
                char *what = psprintf("%s has %s at position %d, expected %d fields", GC[g].type,
                                      att->attisdropped ? "a dropped field" : "an added field", a + 1, want);

                ReleaseTupleDesc(td);
                guard_refuse(what, NULL, NULL, NULL);
            }
            found = !att || att->attisdropped ? "no column" : psprintf("%s %s", NameStr(att->attname), type_label(att->atttypid));
            ReleaseTupleDesc(td);
            ereport(ERROR, (errcode(ERRCODE_DATATYPE_MISMATCH),
                            errmsg("authorization catalog mismatch at %s.%s", GC[g].type, GC[g].f[a][0]),
                            errdetail("Expected %s %s, found %s.", GC[g].f[a][0], GC[g].f[a][1], found)));
        }
        ReleaseTupleDesc(td);
    }
}

static void
bind_input(Input *in, const InDesc *d, const char *const *types)
{
    Relation r;

    guard_relation(d->table, d->col, types);
    r = graph_open_relation("public", d->table);

    in->name = d->table;
    in->relid = RelationGetRelid(r);
    each_for (int c = 1, (c < MAXC), (c++))
        if (d->col[c])
            in->col[c] = graph_column(r, d->col[c]);
    each_for (int x = 0, (x < 4 && d->ix[x][0]), (x++))
    {
        AttrNumber cols[4];
        int w = 0;

        each_for (, (w < 4 && d->ix[x][w]), (w++))
            cols[w] = in->col[d->ix[x][w]];
        in->ix[x] = graph_btree_prefix(r, w, cols);
    }
    in->rel = r;
}

static SysScanDesc
scan_at(Snapshot snapshot, Input *in, int ix, int nk, KS *ks)
{
    ScanKeyData k[4];

    each_for (int i = 0, (i < nk), (i++))
    {
        AttrNumber a = in->col[ks[i].col];

        if (ks[i].flags == KS_ISNULL || ks[i].flags == KS_NOTNULL)
            ScanKeyEntryInitialize(&k[i], SK_ISNULL | (ks[i].flags == KS_ISNULL ? SK_SEARCHNULL : SK_SEARCHNOTNULL),
                                   a, InvalidStrategy, InvalidOid, InvalidOid, InvalidOid, (Datum) 0);
        else if (ks[i].flags == KS_GT)
            ScanKeyEntryInitialize(&k[i], 0, a, BTGreaterStrategyNumber, InvalidOid, InvalidOid, F_UUID_GT,
                                   ks[i].val);
        else
            graph_equality_key(&k[i], in->rel, a, ks[i].flags, ks[i].val);
    }
    in->scans++;
    return graph_scan_begin(in->rel, in->ix[ix], snapshot, nk, k);
}

static SysScanDesc
scan_open(Frame *F, Input *in, int ix, int nk, KS *ks)
{
    return scan_at(F->snap, in, ix, nk, ks);
}

static HeapTuple
scan_next(Input *in, SysScanDesc s)
{
    HeapTuple t = graph_scan_next(s);

    if (t)
        in->rows++;
    return t;
}

#define FLD(in, t, c, nl) graph_field((in)->rel, (t), (in)->col[c], (nl))

static int
fld_enum(Input *in, HeapTuple t, int c, const EnumMap *m)
{
    bool nl;
    Datum d = FLD(in, t, c, &nl);

    return nl ? -1 : enum_idx(m, DatumGetObjectId(d));
}

static Oid
fld_oid(Input *in, HeapTuple t, int c, bool *nl)
{
    Datum d = FLD(in, t, c, nl);

    return *nl ? InvalidOid : DatumGetObjectId(d);
}

static int64
fld_int8(Input *in, HeapTuple t, int c, bool *nl)
{
    Datum d = FLD(in, t, c, nl);

    return *nl ? 0 : DatumGetInt64(d);
}

static bool
fld_bool(Input *in, HeapTuple t, int c)
{
    bool nl;
    Datum d = FLD(in, t, c, &nl);

    return !nl && DatumGetBool(d);
}

static char *
fld_text(Input *in, HeapTuple t, int c)
{
    bool nl;
    Datum d = FLD(in, t, c, &nl);

    return nl ? NULL : TextDatumGetCString(d);
}

static GNode *
fld_node(Frame *F, Input *in, HeapTuple t, int c)
{
    bool nl;
    Datum d = FLD(in, t, c, &nl);

    return nl ? NULL : node_get(F, DatumGetUUIDP(d));
}

static int
fld_pnode(Frame *F, Input *in, HeapTuple t, int c)
{
    bool nl;
    Datum d = FLD(in, t, c, &nl);

    return nl ? -1 : prog_node(F, DatumGetUUIDP(d));
}

static Bitmapset *
enumset(Datum d, const EnumMap *m)
{
    ArrayType *a = DatumGetArrayTypeP(d);
    Datum *el;
    bool *nl;
    int n;
    Bitmapset *s = NULL;

    deconstruct_array(a, ARR_ELEMTYPE(a), sizeof(Oid), true, TYPALIGN_INT, &el, &nl, &n);
    each_for (int i = 0, (i < n), (i++))
        if (!nl[i] && enum_idx(m, DatumGetObjectId(el[i])) >= 0)
            s = bms_add_member(s, enum_idx(m, DatumGetObjectId(el[i])));
    return s;
}

static Bitmapset *
fld_enumset(Input *in, HeapTuple t, int c, const EnumMap *m, bool *nl)
{
    Datum d = FLD(in, t, c, nl);

    return *nl ? NULL : enumset(d, m);
}

static void
array_of(Datum d, Datum **el, bool **nl, int *n)
{
    ArrayType *a = DatumGetArrayTypeP(d);
    int16 len;
    bool byval;
    char align;

    get_typlenbyvalalign(ARR_ELEMTYPE(a), &len, &byval, &align);
    deconstruct_array(a, ARR_ELEMTYPE(a), len, byval, align, el, nl, n);
}

/* the reference's text of a scalar: coalesce(string, boolean::text, number::text) */
static int32
scalar_txt(Frame *F, Datum d)
{
    HeapTupleHeader h = DatumGetHeapTupleHeader(d);
    HeapTupleData tup;
    bool nl;
    Datum v;

    tup.t_len = HeapTupleHeaderGetDatumLength(h);
    ItemPointerSetInvalid(&tup.t_self);
    tup.t_tableOid = InvalidOid;
    tup.t_data = h;
    v = heap_getattr(&tup, F->sc_str, F->sc_desc, &nl);
    if (!nl)
    {
        text *t = DatumGetTextPP(v);
        int len = VARSIZE_ANY_EXHDR(t);
        char buf[128];

        if (len >= (int) sizeof(buf))
            return intern(F, text_to_cstring(t));
        memcpy(buf, VARDATA_ANY(t), len);
        buf[len] = 0;
        return intern(F, buf);
    }
    v = heap_getattr(&tup, F->sc_bool, F->sc_desc, &nl);
    if (!nl)
        return intern(F, DatumGetBool(v) ? "true" : "false");
    v = heap_getattr(&tup, F->sc_num, F->sc_desc, &nl);
    if (!nl)
        return intern(F, DatumGetCString(DirectFunctionCall1(numeric_out, v)));
    return -1;
}

static Datum
uuid_array(NodeList *l)
{
    Datum *d = palloc(Max(l->n, 1) * sizeof(Datum));

    each_for (int i = 0, (i < l->n), (i++))
        d[i] = UUIDPGetDatum(&l->v[i]->id);
    return PointerGetDatum(construct_array(d, l->n, UUIDOID, UUID_LEN, false, TYPALIGN_CHAR));
}

static Oid
crole_oid(Frame *F, int rel)
{
    return rel < 0 ? InvalidOid : F->rel_crole[rel];
}

static int
crole_rel(Frame *F, Oid crole)
{
    int i = enum_idx(&F->e_crole, crole);

    return i < 0 ? -1 : F->crole_rel[i];
}

static int32
kind_of(Frame *F, Input *in, HeapTuple t, int c)
{
    int k = fld_enum(in, t, c, &F->e_kind);

    return k < 0 ? -1 : F->kind_code[k];
}

/* ------------------------------------------------------------------------------------------------ program build */
/* Every rule and declaration table is read once, whole (type-level rows only: entity overrides and resource-bound
 * allowed-role rows are instance data, read per call), and every whole-program check runs here. */

static CGroup *
group_obj(Frame *F, int64 id)
{
    Key k = {0, M_COND, (int32) (id >> 32), (int32) id};
    Ent *e = F->prog ? kput(F->kp, k) : kv_lookup(F->kp, k);
    static CGroup empty = {-2, 0, 0, false, NULL};

    if (!e || (!e->p && !F->prog))
        return &empty;          /* a call names a group the program has not: no predicates, it holds */
    if (!e->p)
    {
        CGroup *g = palloc0(sizeof(CGroup));

        g->idx = F->ngroup++;
        F->groups = F->groups ? repalloc(F->groups, F->ngroup * sizeof(CGroup *)) : palloc(sizeof(CGroup *));
        F->groups[g->idx] = g;
        kget(F->kp, M_COND, 0, (int32) (id >> 32), (int32) id)->p = g;
        return g;
    }
    return e->p;
}

static Crit *
crit_obj(Frame *F, int64 id)
{
    Key k = {0, M_CRIT, (int32) (id >> 32), (int32) id};
    Ent *e = F->prog ? kput(F->kp, k) : kv_lookup(F->kp, k);
    static Crit dangling = {.idx = -2, .sm = -1, .res = -1, .anchor = -1};

    if (!e || (!e->p && !F->prog))
        return &dangling;       /* a reference without its row never holds */
    if (!e->p)
    {
        Crit *c = palloc0(sizeof(Crit));

        c->idx = F->ncrit++;
        c->id = id;
        c->sm = -1;
        c->res = -1;
        c->anchor = -1;
        kget(F->kp, M_CRIT, 0, (int32) (id >> 32), (int32) id)->p = c;
        return c;
    }
    return e->p;
}

static CGroup *
cond_of(Frame *F, Input *in, HeapTuple t, int c)
{
    bool nl;
    int64 id = fld_int8(in, t, c, &nl);

    return nl ? NULL : group_obj(F, id);
}

static void
rl_push(RuleList *l, Rule *r)
{
    if ((l->n & (l->n - 1)) == 0)
        l->v = l->n ? repalloc(l->v, 2 * l->n * sizeof(Rule *)) : palloc(sizeof(Rule *));
    l->v[l->n++] = r;
}

static int
rule_cmp(const void *a, const void *b)
{
    return (*(Rule *const *) a)->cost - (*(Rule *const *) b)->cost;
}

/* one decoder for the grant, inheritance and implication rows */
static Rule *
read_rule(Frame *F, int k, Input *in, HeapTuple t)
{
    Rule *r = palloc0(sizeof(Rule));
    bool nl;

    r->ttype = fld_enum(in, t, RR_TTYPE, &F->e_type);
    r->tkind = kind_of(F, in, t, RR_TKIND);
    r->tid = F->prog ? NULL : fld_node(F, in, t, RR_TID);
    r->cond = cond_of(F, in, t, RR_COND);
    r->priv = r->edge = r->source = -1;
    if (k == RK_GRANT)
    {
        r->c = crit_obj(F, fld_int8(in, t, RR_A, &nl));
        r->priv = fld_enum(in, t, RR_B, &F->e_priv);
        r->cascade = fld_bool(in, t, RR_C);
    }
    else if (k == RK_INH)
    {
        r->edge = fld_enum(in, t, RR_A, &F->e_edge);
        r->excl = fld_enumset(in, t, RR_B, &F->e_priv, &nl);
    }
    else
    {
        r->source = fld_enum(in, t, RR_A, &F->e_priv);
        r->priv = fld_enum(in, t, RR_B, &F->e_priv);
    }
    if (k != RK_INH)
        r->id = fld_int8(in, t, RR_ID, &nl);
    r->cost = Max(r->c ? r->c->cost : 0, r->cond ? r->cond->cost : 0);
    r->cost_rev = Max(r->c ? r->c->cost_rev : 0, r->cond ? r->cond->cost : 0);
    return r;
}

/* an allowed-role row: -1 any holder, -2 an exact holder type that is NULL (matches no holder) */
static void
read_car(Frame *F, Input *in, HeapTuple t, CarList *l, bool bound)
{
    bool nl, mn, tn;
    HeapTupleHeader h = DatumGetHeapTupleHeader(FLD(in, t, CA_ATYPE, &nl));
    Datum md = GetAttributeByNum(h, 1, &mn), td = GetAttributeByNum(h, 2, &tn);
    Car *c;

    if (l->n == l->cap)
        l->cap = Max(4, 2 * l->cap), l->v = l->v ? repalloc(l->v, l->cap * sizeof(Car)) : palloc(l->cap * sizeof(Car));
    c = &l->v[l->n++];
    c->bound = bound;
    c->htype = mn || !kw(DatumGetObjectId(md), "exact") ? -1 : tn ? -2 : enum_idx(&F->e_type, DatumGetObjectId(td));
    c->acts_for = fld_bool(in, t, CA_ACTSFOR);
    c->prole = fld_enumset(in, t, CA_PROLES, &F->e_rel, &c->prole_null);
    c->ptypes = fld_enumset(in, t, CA_PTYPES, &F->e_type, &c->ptypes_null);
}

static void
build_vocab(Frame *F)
{
    TupleDesc sd;

    guard_composites(F->crel);      /* the catalog guard, before any row is read */

    each_for (int i = 0, (i < N_IN), (i++))
        bind_input(&F->in[i], &D[i], DT[i]);
#define ENUM_OF(m, i, c) enum_load(&F->m, getBaseType(TupleDescAttr(RelationGetDescr(F->in[i].rel), F->in[i].col[c] - 1)->atttypid))
    ENUM_OF(e_type, I_ENTITY, E_TYPE);
    ENUM_OF(e_kind, I_GRANT, RR_TKIND);
    ENUM_OF(e_priv, I_GRANT, RR_B);
    ENUM_OF(e_rel, I_CRIT, CR_REL);
    ENUM_OF(e_aud, I_CRIT, CR_AUD);
    ENUM_OF(e_edge, I_CRIT, CR_EDGE);
    ENUM_OF(e_crole, I_CRED, C_ROLE);
    ENUM_OF(e_fact, I_FACT, FA_FACT);
    sd = lookup_rowtype_tupdesc(getBaseType(TupleDescAttr(RelationGetDescr(F->in[I_FACT].rel),
                                                          F->in[I_FACT].col[FA_VALUE] - 1)->atttypid), -1);
    each_for (int i = 0, (i < sd->natts), (i++))
    {
        const char *nm = NameStr(TupleDescAttr(sd, i)->attname);

        if (strcmp(nm, "boolean_value") == 0) F->sc_bool = i + 1;
        else if (strcmp(nm, "number_value") == 0) F->sc_num = i + 1;
        else if (strcmp(nm, "string_value") == 0) F->sc_str = i + 1;
    }
    F->sc_desc = CreateTupleDescCopy(sd);
    {
        Oid typs[] = {F->e_type.typid, F->e_kind.typid, F->e_priv.typid, F->e_rel.typid, F->e_aud.typid,
                      F->e_edge.typid, F->e_crole.typid, F->e_fact.typid, sd->tdtypeid};

        each_for (int i = 0, (i < (int) lengthof(typs)), (i++))
            F->typhash[F->ntyphash++] = GetSysCacheHashValue1(TYPEOID, ObjectIdGetDatum(typs[i]));
    }
    ReleaseTupleDesc(sd);
    F->type_txt = palloc(F->e_type.n * sizeof(int32));
    each_for (int i = 0, (i < F->e_type.n), (i++))
        F->type_txt[i] = intern(F, F->e_type.label[i]);
    F->kind_code = palloc(Max(F->e_kind.n, 1) * sizeof(int32));
    each_for (int k = 0, (k < F->e_kind.n), (k++))
        F->kind_code[k] = intern(F, F->e_kind.label[k]);
    F->rel_crole = palloc(Max(F->e_rel.n, 1) * sizeof(Oid));
    each_for (int r = 0, (r < F->e_rel.n), (r++))
    {
        int i = enum_find(&F->e_crole, F->e_rel.label[r]);

        F->rel_crole[r] = i < 0 ? InvalidOid : F->e_crole.oid[i];
    }
    F->crole_rel = palloc(Max(F->e_crole.n, 1) * sizeof(int));
    each_for (int i = 0, (i < F->e_crole.n), (i++))
        F->crole_rel[i] = enum_find(&F->e_rel, F->e_crole.label[i]);
    F->types = palloc0(F->e_type.n * sizeof(TypeCfg));
    F->edges = palloc0(F->e_edge.n * sizeof(EdgeProg *));
    F->grants = palloc0(F->e_type.n * F->e_priv.n * sizeof(RuleList));
    F->impls = palloc0(F->e_type.n * F->e_priv.n * sizeof(RuleList));
    F->fdef = palloc0(Max(F->e_fact.n * F->e_type.n, 1) * sizeof(FactDef));
    F->cars = palloc0(F->e_type.n * F->e_rel.n * sizeof(CarList));
}

static void
edge_flags(EdgeProg *e)
{
    e->ancestral = e->chain = e->invertible = true;
    e->single = e->nvar == 1;
    e->anchor_type = -2;        /* the type every variant ends on, -1 when not one type */
    each_for (int v = 0, (v < e->nvar), (v++))
        each_for (int s = 0, (s < e->var[v].nsteps), (s++))
        {
            Step *st = &e->var[v].steps[s];
            bool up = st->kind == SK_PARENT && st->fwd;

            if (s == e->var[v].nsteps - 1)
                e->anchor_type = (e->anchor_type == -2 || e->anchor_type == st->ctype) ? st->ctype : -1;
            e->ancestral = e->ancestral && up && !st->incl;     /* strict ancestors: no cycle passes through it */
            e->chain = e->chain && up;                          /* the node and its ancestors */
            e->invertible = e->invertible && !st->repeat && st->kind != SK_CREATOR;
            e->fwd_cred = e->fwd_cred || (st->kind == SK_CREDENTIAL && st->fwd);  /* reads an actor's credentials */
            e->single = e->single && ((up && (!st->repeat || st->pick != PK_EACH)) || st->kind == SK_CREATOR);
        }
    if (e->anchor_type == -2)
        e->anchor_type = -1;
    e->plain_parent = e->nvar == 1 && e->var[0].nsteps == 1 && e->var[0].steps[0].kind == SK_PARENT
        && e->var[0].steps[0].fwd && !e->var[0].steps[0].repeat && e->var[0].steps[0].ctype < 0
        && e->var[0].steps[0].ptype < 0 && !e->var[0].steps[0].ocond && !e->var[0].steps[0].wcond;
}

/* every edge program: steps by (relation, variant, ordinal) */
static void
build_edges(Frame *F)
{
    Input *in = inp(F, I_STEP);
    SysScanDesc s = scan_open(F, in, 0, 0, NULL);
    HeapTuple t;
    bool nl;

    each_while (((t = scan_next(in, s))))
    {
        int e = fld_enum(in, t, ST_REL, &F->e_edge), v = DatumGetInt16(FLD(in, t, ST_VAR, &nl));
        EdgeProg *p;
        Step *st;
        Oid o;
        char *rr;

        if (e < 0 || v < 1)
            continue;
        p = F->edges[e] ? F->edges[e] : (F->edges[e] = palloc0(sizeof(EdgeProg)));
        if (v > p->nvar)
        {
            p->var = p->nvar ? repalloc(p->var, v * sizeof(Variant)) : palloc(v * sizeof(Variant));
            memset(&p->var[p->nvar], 0, (v - p->nvar) * sizeof(Variant));
            p->nvar = v;
        }
        p->var[v - 1].steps = p->var[v - 1].nsteps
            ? repalloc(p->var[v - 1].steps, (p->var[v - 1].nsteps + 1) * sizeof(Step)) : palloc(sizeof(Step));
        st = &p->var[v - 1].steps[p->var[v - 1].nsteps++];
        memset(st, 0, sizeof(Step));
        o = fld_oid(in, t, ST_KIND, &nl);
        st->kind = kw(o, "parent") ? SK_PARENT : kw(o, "creator") ? SK_CREATOR : kw(o, "reference") ? SK_REFERENCE
            : SK_CREDENTIAL;
        st->fwd = kw(fld_oid(in, t, ST_DIR, &nl), "forward");
        o = fld_oid(in, t, ST_PICK, &nl);
        st->pick = kw(o, "each") ? PK_EACH : kw(o, "nearest") ? PK_NEAREST : kw(o, "topmost") ? PK_TOPMOST : PK_TERMINAL;
        st->repeat = fld_bool(in, t, ST_REPEAT);
        st->incl = fld_bool(in, t, ST_INCL);
        rr = fld_text(in, t, ST_REFROLE);
        st->refrole = rr ? intern(F, rr) : -1;
        o = fld_oid(in, t, ST_CROLE, &nl);
        st->crole = nl ? -1 : crole_rel(F, o);
        st->ctype = fld_enum(in, t, ST_CTYPE, &F->e_type);
        st->ptype = fld_enum(in, t, ST_PTYPE, &F->e_type);
        st->ocond = cond_of(F, in, t, ST_OCOND);    /* nullable ids: a group object, filled by build_groups */
        st->wcond = cond_of(F, in, t, ST_WCOND);
    }
    systable_endscan(s);
    each_for (int e = 0, (e < F->e_edge.n), (e++))
        if (F->edges[e])
            edge_flags(F->edges[e]);
}

static int
pred_cmp(const void *a, const void *b)
{
    return (*(Pred *const *) a)->cost - (*(Pred *const *) b)->cost;
}

/* every predicate, grouped, in cost order (the edge flags are known) */
static void
build_groups(Frame *F)
{
    Input *in = inp(F, I_PRED);
    SysScanDesc s = scan_open(F, in, 0, 0, NULL);
    HeapTuple t;

    each_while (((t = scan_next(in, s))))
    {
        Pred *p = palloc0(sizeof(Pred));
        bool nl;
        CGroup *g = group_obj(F, fld_int8(in, t, PR_GROUP, &nl));
        Oid node = fld_oid(in, t, PR_NODE, &nl);
        char *fact = fld_text(in, t, PR_FACT);
        Datum *el;
        bool *nulls;
        int n;
        bool chain;

        p->place = kw(node, "self") ? PL_SELF : kw(node, "exact") ? PL_EXACT : PL_EDGE;
        p->res = fld_pnode(F, in, t, PR_RES);
        p->edge = fld_enum(in, t, PR_EDGE, &F->e_edge);
        p->fact = -1;
        if (strcmp(fact, "entity_type") == 0) p->what = WH_TYPE;
        else if (strcmp(fact, "entity_kind") == 0) p->what = WH_KIND;
        else if (strcmp(fact, "answer") == 0) p->what = WH_ANSWER;
        else p->what = WH_FACT, p->fact = enum_find(&F->e_fact, fact);
        array_of(FLD(in, t, PR_VALUES, &nl), &el, &nulls, &n);
        p->vals = palloc(Max(n, 1) * sizeof(int32));
        each_for (int i = 0, (i < n), (i++))
        {
            int32 v = nulls[i] ? -1 : scalar_txt(F, el[i]);

            if (p->what == WH_ANSWER)
                v = v < 0 ? -1 : enum_find(&F->e_priv, str_of(F, v));
            if (v >= 0)
                p->vals[p->nvals++] = v;
        }
        chain = p->place != PL_EDGE || p->edge < 0 || !F->edges[p->edge] || F->edges[p->edge]->chain;
        p->cost = p->what == WH_TYPE ? (chain ? 0 : 4) : p->what == WH_FACT ? (chain ? 2 : 4)
            : p->what == WH_ANSWER ? 3 : 4;
        g->has_answer = g->has_answer || p->what == WH_ANSWER;
        g->cost = Max(g->cost, p->cost);
        g->pred = g->npred ? repalloc(g->pred, (g->npred + 1) * sizeof(Pred *)) : palloc(sizeof(Pred *));
        g->pred[g->npred++] = p;
    }
    systable_endscan(s);
    each_for (int i = 0, (i < F->ngroup), (i++))
        if (F->groups[i]->npred > 1)
        {
            AZ_POLL();
            qsort(F->groups[i]->pred, F->groups[i]->npred, sizeof(Pred *), pred_cmp);
        }
}

/* every criterion with its required leaves; q18 = a required criterion with requirements of its own */
static void
build_crits(Frame *F)
{
    Input *in = inp(F, I_CREQ);
    SysScanDesc s = scan_open(F, in, 0, 0, NULL);
    HeapTuple t;
    List *all = NIL;
    ListCell *lc;
    bool nl;

    each_while (((t = scan_next(in, s))))
    {
        Crit *c = crit_obj(F, fld_int8(in, t, RQ_CRIT, &nl));

        c->req = c->nreq ? repalloc(c->req, (c->nreq + 1) * sizeof(Crit *)) : palloc(sizeof(Crit *));
        c->req[c->nreq++] = crit_obj(F, fld_int8(in, t, RQ_REQ, &nl));
    }
    systable_endscan(s);
    in = inp(F, I_CRIT);
    s = scan_open(F, in, 0, 0, NULL);
    each_while (((t = scan_next(in, s))))
    {
        Crit *c = crit_obj(F, fld_int8(in, t, CR_ID, &nl));
        Oid sm = fld_oid(in, t, CR_SM, &nl), mode = fld_oid(in, t, CR_MODE, &nl);

        c->sm = kw(sm, "held") ? SM_HELD : kw(sm, "identity") ? SM_IDENT : SM_AUD;
        c->mode = nl ? MO_NONE : kw(mode, "self") ? MO_SELF : kw(mode, "exact") ? MO_EXACT
            : kw(mode, "edge") ? MO_EDGE : MO_ANY;
        c->rel = fld_enum(in, t, CR_REL, &F->e_rel);
        c->aud = fld_enum(in, t, CR_AUD, &F->e_aud);
        c->res = fld_pnode(F, in, t, CR_RES);
        c->edge = fld_enum(in, t, CR_EDGE, &F->e_edge);
        c->rtype = fld_enum(in, t, CR_RTYPE, &F->e_type);
        c->cond = cond_of(F, in, t, CR_COND);
        all = lappend(all, c);
    }
    systable_endscan(s);
    each(lc, all)
        each_for (int i = 0, (i < ((Crit *) lfirst(lc))->nreq), (i++))
            F->q18 = F->q18 || ((Crit *) lfirst(lc))->req[i]->nreq > 0;
    /* node independence and cost; the required criteria are leaves */
    each_for (int pass = 0, (pass < 2), (pass++))
        each(lc, all)
        {
            Crit *c = lfirst(lc);
            EdgeProg *e = c->edge >= 0 ? F->edges[c->edge] : NULL;

            c->indep = (c->sm == SM_AUD || (c->sm == SM_IDENT && (c->mode == MO_ANY || c->mode == MO_EXACT))
                        || (c->sm == SM_HELD && c->mode == MO_EXACT)) && c->cond == NULL;
            c->cost = c->indep ? 0 : (c->mode == MO_EDGE && e && !e->chain) ? 4 : 1;
            /* walked back once per call from the subject's anchors: the class of a keyed probe */
            c->anchor = c->sm == SM_HELD && c->mode == MO_EDGE && e && !e->chain && e->invertible && c->rel >= 0
                ? (c->rtype >= 0 ? c->rtype : e->anchor_type) : -1;
            c->cost_rev = c->cost == 4 && c->anchor >= 0 ? 1 : c->cost;
            c->cost = Max(c->cost, c->cond ? c->cond->cost : 0);
            c->cost_rev = Max(c->cost_rev, c->cond ? c->cond->cost : 0);
            each_for (int i = 0, (i < c->nreq), (i++))
                c->indep = c->indep && c->req[i]->indep, c->cost = Max(c->cost, c->req[i]->cost),
                    c->cost_rev = Max(c->cost_rev, c->req[i]->cost_rev);
        }
}

/* the type-level rows of the three rule tables (target_id IS NULL) and the eligibility rows */
static void
build_rules(Frame *F)
{
    static const int tab[3] = {I_GRANT, I_INH, I_IMPL};
    Input *in;
    SysScanDesc s;
    HeapTuple t;
    bool nl;

    each_for (int k = 0, (k < 3), (k++))
    {
        KS key = {RR_TID, KS_ISNULL, 0};

        in = inp(F, tab[k]);
        s = scan_open(F, in, 0, 1, &key);
        each_while (((t = scan_next(in, s))))
        {
            Rule *r = read_rule(F, k, in, t);

            if (r->ttype < 0)
                continue;
            if (k == RK_INH)
                rl_push(&F->types[r->ttype].inh, r);
            else if (r->priv >= 0)
                rl_push(&(k == RK_GRANT ? F->grants : F->impls)[r->ttype * F->e_priv.n + r->priv], r);
        }
        systable_endscan(s);
    }
    each_for (int i = 0, (i < F->e_type.n * F->e_priv.n), (i++))
    {
        if (F->grants[i].n > 1)
        {
            AZ_POLL();
            qsort(F->grants[i].v, F->grants[i].n, sizeof(Rule *), rule_cmp);
        }
        if (F->impls[i].n > 1)
        {
            AZ_POLL();
            qsort(F->impls[i].v, F->impls[i].n, sizeof(Rule *), rule_cmp);
        }
    }
    in = inp(F, I_ELIG);
    s = scan_open(F, in, 0, 0, NULL);
    each_while (((t = scan_next(in, s))))
    {
        Rule *e = palloc0(sizeof(Rule));

        e->stype = fld_enum(in, t, EL_STYPE, &F->e_type);
        e->skind = kind_of(F, in, t, EL_SKIND);
        e->ttype = fld_enum(in, t, EL_TTYPE, &F->e_type);
        e->tkind = kind_of(F, in, t, EL_TKIND);
        e->c = crit_obj(F, fld_int8(in, t, EL_CRIT, &nl));
        if (e->ttype >= 0)
            rl_push(&F->types[e->ttype].elig, e);
    }
    systable_endscan(s);
}

/* the declarations: entity types (with their specialization tables), type-level allowed-role rows, lifecycle
 * states and fact types */
static void
build_decls(Frame *F)
{
    Input *in = inp(F, I_ETC);
    SysScanDesc s = scan_open(F, in, 0, 0, NULL);
    HeapTuple t;
    bool nl;
    KS key = {CA_RID, KS_ISNULL, 0};

    each_for (int i = 0, (i < F->e_type.n), (i++))
        F->types[i].ceil_null = F->types[i].aud_null = true, F->types[i].pub = -1;
    each_while (((t = scan_next(in, s))))
    {
        int type = fld_enum(in, t, TC_TYPE, &F->e_type);
        TypeCfg *c;
        char *spec, *kcol, *scol;
        Datum d;

        if (type < 0)
            continue;
        c = &F->types[type];
        c->lk = fld_oid(in, t, TC_LK, &nl);
        c->has_lk = !nl;
        c->pcap = fld_bool(in, t, TC_PCAP);
        c->is_actor = fld_bool(in, t, TC_ISACT);
        c->pub = fld_enum(in, t, TC_PUB, &F->e_priv);
        c->proles = fld_enumset(in, t, TC_PROLES, &F->e_rel, &nl);
        c->ceil = fld_enumset(in, t, TC_CEIL, &F->e_priv, &c->ceil_null);
        c->aud = fld_enumset(in, t, TC_AUD, &F->e_aud, &c->aud_null);
        d = FLD(in, t, TC_KAUD, &nl);
        if (!nl)
        {
            Datum *el;
            bool *nulls;
            int n;

            array_of(d, &el, &nulls, &n);
            c->kaud_kind = palloc(Max(n, 1) * sizeof(int32));
            c->kaud_set = palloc(Max(n, 1) * sizeof(Bitmapset *));
            each_for (int i = 0, (i < n), (i++))
            {
                HeapTupleHeader h;
                bool kn, an;
                Datum kd, ad;

                if (nulls[i])
                    continue;
                h = DatumGetHeapTupleHeader(el[i]);
                kd = GetAttributeByNum(h, 1, &kn);
                ad = GetAttributeByNum(h, 2, &an);
                c->kaud_kind[c->nkaud] = kn ? -1 : F->kind_code[enum_idx(&F->e_kind, DatumGetObjectId(kd))];
                c->kaud_set[c->nkaud++] = an ? NULL : enumset(ad, &F->e_aud);
            }
        }
        spec = fld_text(in, t, TC_SPEC);
        kcol = fld_text(in, t, TC_KCOL);
        scol = fld_text(in, t, TC_SCOL);
        if (spec && (kcol || scol))
        {
            InDesc sd = {spec, {[SP_ID] = "id", [SP_KIND] = kcol, [SP_STATUS] = scol}, {{SP_ID}}};
            bool isvarlena;

            /* the kind column: the kind enum, or its label as text (the reference fixture's specialization table) */
            static const char *const st[MAXC] = {[SP_ID] = "uuid", [SP_KIND] = "authz_entity_kind", [SP_STATUS] = "text"};

            bind_input(&c->spec, &sd, st);
            c->spec.name = MemoryContextStrdup(F->pcx, spec);
            if (kcol)
                getTypeOutputInfo(TupleDescAttr(RelationGetDescr(c->spec.rel), c->spec.col[SP_KIND] - 1)->atttypid,
                                  &c->kind_out, &isvarlena);
            if (scol)
                getTypeOutputInfo(TupleDescAttr(RelationGetDescr(c->spec.rel), c->spec.col[SP_STATUS] - 1)->atttypid,
                                  &c->status_out, &isvarlena);
            table_close(c->spec.rel, NoLock);
            c->spec.rel = NULL;
        }
    }
    systable_endscan(s);
    in = inp(F, I_CAR);
    s = scan_open(F, in, 0, 1, &key);
    each_while (((t = scan_next(in, s))))
    {
        int rt = fld_enum(in, t, CA_RTYPE, &F->e_type), rl = crole_rel(F, fld_oid(in, t, CA_ROLE, &nl));

        if (rt >= 0 && rl >= 0)
            read_car(F, in, t, &F->cars[rt * F->e_rel.n + rl], false);
    }
    systable_endscan(s);
    F->hkids = palloc0(F->e_type.n * sizeof(Bitmapset *));
    in = inp(F, I_HIER);
    s = scan_open(F, in, 0, 0, NULL);
    each_while (((t = scan_next(in, s))))
    {
        int pt = fld_enum(in, t, H_PARENT, &F->e_type), ct = fld_enum(in, t, H_CHILD, &F->e_type);

        if (pt >= 0 && ct >= 0)
            F->hkids[pt] = bms_add_member(F->hkids[pt], ct);
    }
    systable_endscan(s);
    in = inp(F, I_LIFE);
    s = scan_open(F, in, 0, 0, NULL);
    each_while (((t = scan_next(in, s))))
    {
        Oid lk = fld_oid(in, t, LS_KIND, &nl);

        kget(F->kp, D_SPEC, 0, (int32) lk, intern(F, fld_text(in, t, LS_STATE)))->st =
            fld_bool(in, t, LS_PRINCIPAL) ? ST_T : ST_F;
    }
    systable_endscan(s);
    in = inp(F, I_FACTTYPE);
    s = scan_open(F, in, 0, 0, NULL);
    each_while (((t = scan_next(in, s))))
    {
        int f = fld_enum(in, t, FT_FACT, &F->e_fact), ty = fld_enum(in, t, FT_TYPE, &F->e_type);
        Datum d = FLD(in, t, FT_DEFAULT, &nl);

        if (f >= 0 && ty >= 0)
            F->fdef[f * F->e_type.n + ty] = (FactDef) {true, nl ? -1 : scalar_txt(F, d)};
    }
    systable_endscan(s);
}

/* q8: edge e reads (through step conditions) an edge on a cycle back to itself */
static bool
edge_dep_cycle(Frame *F, int e, int8 *color)
{
    EdgeProg *p = F->edges[e];

    if (!p || color[e] == 2)
        return false;
    if (color[e] == 1)
        return true;
    color[e] = 1;
    each_for (int v = 0, (v < p->nvar), (v++))
        each_for (int s = 0, (s < p->var[v].nsteps), (s++))
        {
            CGroup *gs[2] = {p->var[v].steps[s].ocond, p->var[v].steps[s].wcond};

            each_for (int g = 0, (g < 2), (g++))
                each_for (int i = 0, (gs[g] && i < gs[g]->npred), (i++))
                    if (gs[g]->pred[i]->place == PL_EDGE && gs[g]->pred[i]->edge >= 0
                        && edge_dep_cycle(F, gs[g]->pred[i]->edge, color))
                        return true;
        }
    color[e] = 2;
    return false;
}

/* a predicate that excludes a row's kind, or two predicates on one single-valued place with disjoint values */
static bool
preds_disjoint(Frame *F, Rule *ra, Pred *a, Pred *b)
{
    if (b == NULL)
    {
        if (ra->tkind < 0 || a->place != PL_SELF || a->what != WH_KIND)
            return false;
        each_for (int j = 0, (j < a->nvals), (j++))
            if (a->vals[j] == ra->tkind)
                return false;
        return true;
    }
    if (a->place != b->place || a->what != b->what || a->what == WH_ANSWER || a->fact != b->fact)
        return false;
    if ((a->place == PL_EXACT && a->res != b->res)
        || (a->place == PL_EDGE && !(a->edge == b->edge && a->edge >= 0 && F->edges[a->edge]
                                      && F->edges[a->edge]->single)))
        return false;
    each_for (int i = 0, (i < a->nvals), (i++))
        each_for (int j = 0, (j < b->nvals), (j++))
            if (a->vals[i] == b->vals[j])
                return false;
    return true;
}

/* two inheritance rows of one type that can never apply at the same node */
static bool
rows_disjoint(Frame *F, Rule *a, Rule *b)
{
    if (a->tkind >= 0 && b->tkind >= 0 && a->tkind != b->tkind)
        return true;
    each_for (int i = 0, (b->cond && i < b->cond->npred), (i++))
        if (preds_disjoint(F, a, b->cond->pred[i], NULL))
            return true;
    each_for (int i = 0, (a->cond && i < a->cond->npred), (i++))
    {
        if (preds_disjoint(F, b, a->cond->pred[i], NULL))
            return true;
        each_for (int j = 0, (b->cond && j < b->cond->npred), (j++))
            if (preds_disjoint(F, a, a->cond->pred[i], b->cond->pred[j]))
                return true;
    }
    return false;
}

static inline Bitmapset *car_roles(Frame *F, Car *c, int T);

/* the whole-program checks: q8, the risk flags and the answer-test places of the validation closure */
static void
build_checks(Frame *F)
{
    int8 *color = palloc0(Max(F->e_edge.n, 1));
    Bitmapset *edges = NULL;
    int e = -1;

    each_for (int i = 0, (i < F->e_edge.n), (i++))
        each_for (int v = 0, (F->edges[i] && v < F->edges[i]->nvar), (v++))
            each_for (int s = 0, (s < F->edges[i]->var[v].nsteps), (s++))
            {
                Step *st = &F->edges[i]->var[v].steps[s];

                F->q8 = F->q8 || (st->ocond && st->ocond->has_answer) || (st->wcond && st->wcond->has_answer);
            }
    each_for (int i = 0, (i < F->e_edge.n && !F->q8), (i++))
        F->q8 = edge_dep_cycle(F, i, color);
    each_for (int ty = 0, (ty < F->e_type.n), (ty++))
    {
        RuleList *l = &F->types[ty].inh;

        each_for (int i = 0, (i < l->n), (i++))
        {
            F->cycle_risk = F->cycle_risk || (l->v[i]->edge >= 0 && F->edges[l->v[i]->edge]
                                              && !F->edges[l->v[i]->edge]->ancestral);
            F->types[ty].inh_ans = F->types[ty].inh_ans || (l->v[i]->cond && l->v[i]->cond->has_answer);
            each_for (int j = i + 1, (j < l->n), (j++))
                F->types[ty].risky = F->types[ty].risky || !rows_disjoint(F, l->v[i], l->v[j]);
        }
        if (l->n > 1)
        {
            AZ_POLL();
            qsort(l->v, l->n, sizeof(Rule *), rule_cmp);
        }
    }
    F->swin = palloc(F->e_type.n * F->e_rel.n * F->e_type.n * sizeof(int16));
    each_for (int x = 0, (x < F->e_type.n * F->e_rel.n), (x++))
        each_for (int h = 0, (h < F->e_type.n), (h++))
        {
            CarList *l = &F->cars[x];
            int best = -1, score = -1;

            each_for (int i = 0, (i < l->n && best != -2), (i++))
                if (l->v[i].htype == -1 || l->v[i].htype == h)
                {
                    int sc = l->v[i].htype >= 0 ? 1 : 0;

                    if (!l->v[i].ptypes_null)
                        best = -2;          /* a parent-type guard: decided per resource */
                    else if (sc > score)
                        score = sc, best = i;
                }
            F->swin[x * F->e_type.n + h] = best;
        }
    F->slend = palloc0(F->e_type.n * F->e_rel.n * sizeof(Bitmapset *));
    each_for (int x = 0, (x < F->e_type.n * F->e_rel.n), (x++))
        each_for (int h = 0, (h < F->e_type.n), (h++))
        {
            int w = F->swin[x * F->e_type.n + h];

            if (F->types[h].pcap && (w == -2 || (w >= 0 && !bms_is_empty(car_roles(F, &F->cars[x].v[w], h)))))
                F->slend[x] = bms_add_member(F->slend[x], h);
        }
    F->ans_exact = palloc(Max(F->npid, 1) * sizeof(int));
    each_for (int g = 0, (g < F->ngroup), (g++))
        each_for (int i = 0, (i < F->groups[g]->npred), (i++))
        {
            Pred *p = F->groups[g]->pred[i];
            bool seen = false;

            if (p->what != WH_ANSWER)
                continue;
            if (p->place == PL_EXACT && p->res >= 0)
            {
                each_for (int j = 0, (j < F->nans_exact), (j++))
                    seen = seen || F->ans_exact[j] == p->res;
                if (!seen)
                    F->ans_exact[F->nans_exact++] = p->res;
            }
            else if (p->place == PL_EDGE && p->edge >= 0)
                edges = bms_add_member(edges, p->edge);
        }
    {
        int size[M_ANCH + 1] = {[M_ANS] = F->e_priv.n, [M_DOWN] = F->e_priv.n, [M_INH] = F->e_priv.n,
                                [M_CRIT] = F->ncrit, [M_COND] = F->ngroup, [M_CONDNA] = F->ngroup, [M_HELD] = F->e_rel.n};

        each_for (int op = 0, (op <= M_ANCH), (op++))
            F->moff[op + 1] = F->moff[op] + size[op];
        F->mwords = (F->moff[M_ANCH + 1] + 31) / 32;
    }
    F->ans_edges = palloc(Max(bms_num_members(edges), 1) * sizeof(int));
    each_while (((e = bms_next_member(edges, e)) >= 0))
    {
        F->ans_edges[F->nans_edges++] = e;
        F->parent_closure = F->parent_closure || (F->edges[e] && F->edges[e]->plain_parent);
    }
}

/* ------------------------------------------------------------------------------------------------ the frame */

static Frame *PF;                   /* the connection's program */
static MemoryContext PF_building;   /* a program context whose build did not finish */
static bool program_stale = true;   /* catalog bindings only: DDL on a bound relation, a new enum label, a type */
static bool callbacks_on;

static void
inval_rel(Datum arg, Oid relid)
{
    each_for (int i = 0, (PF && i < N_IN), (i++))
        program_stale = program_stale || PF->in[i].relid == relid;
    each_for (int t = 0, (PF && t < PF->e_type.n), (t++))
        program_stale = program_stale || PF->types[t].spec.relid == relid;
    each_for (int g = 0, (PF && g < N_GC), (g++))
        program_stale = program_stale || PF->crel[g] == relid;   /* a guarded composite changed */
    program_stale = program_stale || !PF || !OidIsValid(relid);
}

static void
inval_sys(Datum arg, int cacheid, uint32 hashvalue)
{
    bool ours = !PF || cacheid != TYPEOID || hashvalue == 0;   /* enum labels, a reset: always */

    each_for (int i = 0, (!ours && i < PF->ntyphash), (i++))
        ours = PF->typhash[i] == hashvalue;
    program_stale = program_stale || ours;      /* a type the program does not bind (a new table's row type): kept */
}

/* A call's frame over the connection's program, built at its first call (no per-call check: type-level rule rows
 * change only with a restart; rows naming an entity are read per call; only the catalog
 * invalidation callbacks drop the program). */
static Frame *
frame_begin(MemoryContext cx)
{
    Frame *F;

    if (!callbacks_on)
    {
        CacheRegisterRelcacheCallback(inval_rel, (Datum) 0);
        CacheRegisterSyscacheCallback(ENUMOID, inval_sys, (Datum) 0);
        CacheRegisterSyscacheCallback(TYPEOID, inval_sys, (Datum) 0);
        callbacks_on = true;
    }
    if (PF_building)
        MemoryContextDelete(PF_building), PF_building = NULL;
    if (PF && program_stale)
        MemoryContextDelete(PF->pcx), PF = NULL;
    F = PF;
    if (!F)
    {
        MemoryContext pcx = PF_building = AllocSetContextCreate(TopMemoryContext, "graph program",
                                                                ALLOCSET_DEFAULT_SIZES);

        program_stale = false;
        F = MemoryContextAllocZero(pcx, sizeof(Frame));
        F->pcx = pcx;
        F->st = strt_create(pcx, 256, NULL);
        F->kp = kv_create(pcx, 256, NULL);
    }
    F->prog = false;
    memset(&F->percall, 0, sizeof(Frame) - offsetof(Frame, percall));
    F->cx = cx;
    F->snap = graph_statement_snapshot();
    /* the one expiry clock, from the transaction mode alone (no argument; the check's third argument is
     * p_proofs): a READ ONLY transaction is evaluated at statement start, a read-write transaction at transaction
     * start; every expiry (direct, lent, path steps both ways, holders, slice) reads it */
    F->now = XactReadOnly ? GetCurrentStatementStartTimestamp() : GetCurrentTransactionStartTimestamp();
    INSTR_TIME_SET_CURRENT(F->t0);
    F->kd = kv_create(cx, 64, NULL);
    F->km = kv_create(cx, 64, NULL);
    F->nt = nt_create(cx, 64, NULL);
    F->st2 = strt_create(cx, 16, NULL);
    F->first_subj = 1;
    F->phase = 1;               /* a node's closure stamp 0 = in no closure */
    each_for (int i = 0, (i < N_IN), (i++))
        F->in[i].rel = NULL, F->in[i].scans = F->in[i].rows = 0;
    each_for (int t = 0, (F->built && t < F->e_type.n), (t++))
        F->types[t].spec.rel = NULL, F->types[t].spec.scans = F->types[t].spec.rows = 0;
    if (!F->built)
    {
        MemoryContext old = MemoryContextSwitchTo(F->pcx);
        instr_time t1;

        F->prog = true;
        build_vocab(F);
        build_edges(F);
        build_groups(F);
        build_crits(F);
        build_rules(F);
        build_decls(F);
        build_checks(F);
        F->prog = false;
        F->built = true;
        MemoryContextSwitchTo(old);
        INSTR_TIME_SET_CURRENT(t1);
        INSTR_TIME_SUBTRACT(t1, F->t0);
        F->us_build = INSTR_TIME_GET_MICROSEC(t1);
        F->built_bytes = MemoryContextMemAllocated(F->pcx, true);
        PF = F;
        PF_building = NULL;
    }
    F->pn = MemoryContextAllocZero(cx, Max(F->npid, 1) * sizeof(GNode *));
    return F;
}

static void
frame_close(Frame *F)
{
    each_for (int i = 0, (i < N_IN), (i++))
        if (F->in[i].rel)
            table_close(F->in[i].rel, NoLock), F->in[i].rel = NULL;
    each_for (int t = 0, (t < F->e_type.n), (t++))
        if (F->types[t].spec.rel)
            table_close(F->types[t].spec.rel, NoLock), F->types[t].spec.rel = NULL;
}

/* ------------------------------------------------------------------------------------------------ accessors */
/* Every accessor answers from what is read, or queues its exact key and answers pending. */

static inline void
wish(Frame *F, int t, GNode *n, int a, int b)
{
    Key k = {n->no, t, a, b};

    wl_push(&F->q, k);
}

static tv
node_ok(Frame *F, GNode *n)
{
    if (n->st == NS_OK)
        return TV_T;
    if (n->st == NS_MISSING)
        return TV_F;
    if (n->st == NS_NEW)
        n->st = NS_WISH, wish(F, D_NODE, n, 0, 0);
    return TV_P;
}

static tv
node_parent(Frame *F, GNode *n, GNode **p)
{
    tv v = node_ok(F, n);

    *p = NULL;
    if (v == TV_T)
        *p = n->parent ? n->parent : (n->parent = n->root ? n : node_get(F, &n->parent_id));
    return v;
}

/* kind and liveness, from the declared columns of the type's specialization table, in one read */
static tv
node_spec(Frame *F, GNode *n)
{
    tv v = node_ok(F, n);

    if (v != TV_T || n->spec_st == NS_OK)
        return v;
    if (n->spec_st == NS_NEW)
    {
        if (!F->types[n->type].spec.relid)
        {
            n->spec_st = NS_OK, n->kind = -1, n->live = true;
            return TV_T;
        }
        n->spec_st = NS_WISH;
        wish(F, D_SPEC, n, n->type, 0);
    }
    return TV_P;
}

static tv
node_kind(Frame *F, GNode *n, int32 *k)
{
    tv v = node_spec(F, n);

    *k = v == TV_T ? n->kind : -1;
    return v;
}

/* a keyed datum: read (st past ST_WISH), or queued */
static tv
data(Frame *F, int t, GNode *n, int a, int b, Ent **out)
{
    Ent *e = kget(F->kd, t, n->no, a, b);

    if (e->st == ST_NONE)
        e->st = ST_WISH, wish(F, t, n, a, b);
    *out = e;
    return e->st == ST_WISH ? TV_P : TV_T;
}

static tv
list(Frame *F, int t, GNode *n, int a, int b, NodeList **out)
{
    Ent *e;
    tv v = data(F, t, n, a, b, &e);

    *out = e->p;
    return v;
}

/* the readable value of a fact: stored, else the type default; -1 = absent. No fact_type row: absent. */
static tv
node_fact(Frame *F, GNode *n, int fact, int32 *val)
{
    tv v = node_ok(F, n);

    *val = -1;
    if (v != TV_T || fact < 0 || !F->fdef[fact * F->e_type.n + n->type].declared)
        return v;
    if (!n->facts)
    {
        n->facts = MemoryContextAlloc(F->cx, F->e_fact.n * sizeof(int32));
        each_for (int i = 0, (i < F->e_fact.n), (i++))
            n->facts[i] = FACT_UNREAD;
    }
    if (n->facts[fact] == FACT_UNREAD)
        n->facts[fact] = FACT_WISHED, wish(F, D_FACT, n, fact, 0);
    *val = n->facts[fact];
    return *val == FACT_WISHED ? TV_P : TV_T;
}

/* the entity overrides of n in rule table k, read per call */
static tv
inst_rows(Frame *F, GNode *n, int k, RuleList **out)
{
    *out = n->rows[k];
    if (n->inst_ok & (1 << k))
        return TV_T;
    if (!(n->inst_wish & (1 << k)))
        n->inst_wish |= 1 << k, wish(F, D_INST, n, k, 0);
    return TV_P;
}

/* the holder holds (rel, R), unexpired. The probe asks and records; a read range of the holder answers absence. */
static tv
cred(Frame *F, int rel, GNode *R, GNode *h)
{
    Key k = {R->no, D_CRED, rel, h->no};
    Ent *e = kv_lookup(F->kd, k);

    if (F->S->probe && h == F->S->actor)
    {
        Ent *a = kget(F->km, D_ASK, R->no, rel, F->phase);
        Key ak = {R->no, 0, rel, 0};

        if (a->st == ST_NONE)
            a->st = ST_T, wl_push(&F->asked, ak);
        return TV_F;
    }
    if (!e && R->st == NS_OK)
    {
        Key hk = {R->no, D_HOLD, rel, -1}, rk = {h->no, D_RANGE, rel, R->type};
        Ent *holders = kv_lookup(F->kd, hk), *r = kv_lookup(F->kd, rk);

        if ((holders && holders->st == ST_OK) || (r && r->st == ST_OK))
            return TV_F;
        if (r && r->st == ST_WISH)
            return TV_P;            /* the queued range read answers it */
    }
    if (rel < 0 || data(F, D_CRED, R, rel, h->no, &e) == TV_P)
        return rel < 0 ? TV_F : TV_P;
    return e->st == ST_T ? TV_T : TV_F;
}

/* the resource-bound allowed-role rows of (R, rel): instance data, read per call for a reached R only, by equality
 * on (resource_type, role, resource_id); no broad probe */
static tv
car_rows(Frame *F, GNode *R, int rel, CarList **out)
{
    static CarList none;
    Ent *e;
    tv v;

    *out = &none;
    if (rel < 0 || !OidIsValid(crole_oid(F, rel)))
        return TV_T;
    v = data(F, D_CAR, R, rel, R->type, &e);
    if (v == TV_T)
        *out = e->p;
    return v;
}

/* ------------------------------------------------------------------------------------------------ set-wise fetch */
/* One pending-key queue. A fetch sorts it by datum and fixed key and reads each group in one scan with its one
 * varying key as an array: only the asked rows enter. */

static void
entity_row(Frame *F, Input *in, HeapTuple t, GNode *n)
{
    bool nl;

    if (n->st == NS_OK)
    {
        F->n_revisit++;
        return;
    }
    F->n_fetched++;
    n->type = fld_enum(in, t, E_TYPE, &F->e_type);
    n->parent_id = *DatumGetUUIDP(FLD(in, t, E_PARENT, &nl));
    n->creator_id = *DatumGetUUIDP(FLD(in, t, E_CREATOR, &nl));
    n->root = memcmp(n->parent_id.data, n->id.data, UUID_LEN) == 0;
    n->st = NS_OK;
}

static bool
unexpired(Frame *F, Input *in, HeapTuple t)
{
    bool nl;
    Datum d = FLD(in, t, C_EXPIRES, &nl);

    return nl || DatumGetTimestampTz(d) > F->now;
}

static inline int
key_cmp3(const Key *a, const Key *b)
{
    return a->t != b->t ? a->t - b->t : a->a != b->a ? (a->a < b->a ? -1 : 1)
        : a->b != b->b ? (a->b < b->b ? -1 : 1) : a->n - b->n;
}
#define ST_SORT key_sort
#define ST_ELEMENT_TYPE Key
#define ST_COMPARE(a, b) key_cmp3((a), (b))
#define ST_SCOPE static
#define ST_DEFINE
#include "lib/sort_template.h"

static int
key_cmp_n(const void *x, const void *y)
{
    const Key *a = x, *b = y;

    return a->n != b->n ? a->n - b->n : a->b - b->b;
}

static void
fetch_scan(Frame *F, Input *in, int ix, int nk, KS *k, int from, int to, int tag, int a, int b, bool rows)
{
    SysScanDesc s = scan_open(F, in, ix, nk, k);
    HeapTuple t;

    each_while (((t = scan_next(in, s))))
    {
        GNode *x = fld_node(F, in, t, from), *y = fld_node(F, in, t, to);
        bool live = rows || tag == D_REF || unexpired(F, in, t);

        if (rows)
        {
            entity_row(F, in, t, y);
            if (y->root)
                continue;
        }
        if (tag == D_RANGE)         /* a read range answers its credentials */
            kget(F->kd, D_CRED, y->no, a, x->no)->st = live ? ST_T : ST_F;
        if (tag == D_HOLD)
            kget(F->kd, D_CRED, x->no, a, y->no)->st = live ? ST_T : ST_F;
        if (live)
            nl_push(kget(F->kd, tag, x->no, a, b)->p, y);
        if (live && !rows)
            (void) node_ok(F, y);   /* the next step reads every listed node: in this fetch, not a pass later */
    }
    systable_endscan(s);
}

/* credentials: per role grouped by holder (resources varying) or by resource (holders varying), whichever gives
 * fewer scans; a holder's roles asked on the same resources share one scan (their product is the asked set). Every
 * scan reads exactly the asked triples. */
typedef struct CGrp { int start, len, role; bool by_res, merged; Datum roles; } CGrp;

static void
fetch_creds(Frame *F, Key *k, int n)
{
    Input *in = inp(F, I_CRED);
    CGrp *g = palloc(n * sizeof(CGrp));
    int ng = 0;

    int je;

    each_for (int i = 0, (i < n), (i = je))      /* one role: sorted by (holder, resource) */
    {
        int nh = 0, nr = 0, y;
        bool by_res;

        each_for (je = i, (je < n && k[je].a == k[i].a), (je++))
            ;
        F->stamp++;
        each_for (int x = i, (x < je), (x++))
        {
            nh += x == i || k[x].b != k[x - 1].b;
            if (F->nodes[k[x].n]->mark != F->stamp)
                F->nodes[k[x].n]->mark = F->stamp, nr++;
        }
        by_res = nr < nh;
        if (by_res)
        {
            AZ_POLL();
            qsort(k + i, je - i, sizeof(Key), key_cmp_n);
        }
        each_for (int x = i, (x < je), (x = y))
        {
            each_for (y = x, (y < je && (by_res ? k[y].n == k[x].n : k[y].b == k[x].b)), (y++))
                ;
            g[ng++] = (CGrp) {x, y - x, k[x].a, by_res, false, ObjectIdGetDatum(crole_oid(F, k[x].a))};
        }
    }
    each_for (int i = 0, (i < ng), (i++))
    {
        Datum roles[64];
        int nro = 0;
        NodeList xs = {0};
        KS ks[3];
        SysScanDesc s;
        HeapTuple t;
        Key *h = &k[g[i].start];

        if (g[i].merged || !OidIsValid(DatumGetObjectId(g[i].roles)))
            continue;
        roles[nro++] = g[i].roles;
        each_for (int j = i + 1, (!g[i].by_res && j < ng && nro < 64), (j++))
        {
            Key *o = &k[g[j].start];
            bool same = !g[j].by_res && !g[j].merged && g[j].len == g[i].len && o->b == h->b
                && OidIsValid(DatumGetObjectId(g[j].roles));

            each_for (int x = 0, (same && x < g[i].len), (x++))
                same = o[x].n == h[x].n;
            if (same)
                g[j].merged = true, roles[nro++] = g[j].roles;
        }
        each_for (int x = 0, (x < g[i].len), (x++))
            nl_push(&xs, F->nodes[g[i].by_res ? h[x].b : h[x].n]);
        ks[0] = (KS) {C_ACTOR, g[i].by_res ? SK_SEARCHARRAY : 0,
                      g[i].by_res ? uuid_array(&xs) : UUIDPGetDatum(&F->nodes[h->b]->id)};
        ks[1] = (KS) {C_ROLE, nro > 1 ? SK_SEARCHARRAY : 0, nro > 1
                      ? PointerGetDatum(construct_array(roles, nro, F->e_crole.typid, sizeof(Oid), true, TYPALIGN_INT))
                      : roles[0]};
        ks[2] = (KS) {C_RESOURCE, g[i].by_res ? 0 : SK_SEARCHARRAY,
                      g[i].by_res ? UUIDPGetDatum(&F->nodes[h->n]->id) : uuid_array(&xs)};
        s = scan_open(F, in, 0, 3, ks);
        each_while (((t = scan_next(in, s))))
        {
            bool nl;
            GNode *a = fld_node(F, in, t, C_ACTOR), *r = fld_node(F, in, t, C_RESOURCE);

            kget(F->kd, D_CRED, r->no, crole_rel(F, fld_oid(in, t, C_ROLE, &nl)), a->no)->st =
                unexpired(F, in, t) ? ST_T : ST_F;
        }
        systable_endscan(s);
    }
    each_for (int i = 0, (i < n), (i++))
    {
        Ent *e = kget(F->kd, D_CRED, k[i].n, k[i].a, k[i].b);

        if (e->st == ST_WISH)
            e->st = ST_F;
    }
}

static void
fetch_group(Frame *F, Key *k, int n)
{
    NodeList xs = {0};
    KS ks[3];
    Input *in;
    SysScanDesc s;
    HeapTuple t;
    bool nl;
    int a = k->a, b = k->b;
    Oid ro = InvalidOid;

    if (k->t == D_CRED)
    {
        fetch_creds(F, k, n);
        return;
    }
    each_for (int i = 0, (i < n), (i++))
    {
        nl_push(&xs, F->nodes[k[i].n]);
        if (k->t == D_FACT)
            xs.v[i]->facts[a] = F->fdef[a * F->e_type.n + xs.v[i]->type].def;     /* no row: the type default */
        else if (k->t > D_FACT)
        {
            Ent *e = kget(F->kd, k->t, k[i].n, a, b);

            e->st = ST_OK;
            e->p = k->t == D_CAR ? palloc0(sizeof(CarList)) : palloc0(sizeof(NodeList));
        }
    }
    ks[0] = (KS) {0, SK_SEARCHARRAY, uuid_array(&xs)};
    if (k->t == D_CSTEP || k->t == D_HOLD || k->t == D_RANGE || k->t == D_CAR)
        ro = crole_oid(F, k->t == D_CSTEP ? b : a);
    switch (k->t)
    {
        case D_NODE:
            in = inp(F, I_ENTITY);
            ks[0].col = E_ID;
            s = scan_open(F, in, 0, 1, ks);
            each_while (((t = scan_next(in, s))))
                entity_row(F, in, t, node_get(F, DatumGetUUIDP(FLD(in, t, E_ID, &nl))));
            systable_endscan(s);
            each_for (int i = 0, (i < n), (i++))
                if (xs.v[i]->st == NS_WISH)
                    xs.v[i]->st = NS_MISSING;
            break;
        case D_SPEC:
            {
                TypeCfg *c = &F->types[a];

                in = &c->spec;
                if (!in->rel)
                    in->rel = table_open(in->relid, AccessShareLock);
                ks[0].col = SP_ID;
                s = scan_open(F, in, 0, 1, ks);
                each_while (((t = scan_next(in, s))))
                {
                    GNode *x = node_get(F, DatumGetUUIDP(FLD(in, t, SP_ID, &nl)));
                    Datum d;

                    if (x->type != a)
                        continue;
                    x->spec_st = NS_OK;
                    x->live = true;
                    if (c->kind_out)
                    {
                        d = FLD(in, t, SP_KIND, &nl);
                        x->kind = nl ? -1 : intern(F, OidOutputFunctionCall(c->kind_out, d));
                    }
                    if (c->status_out)
                    {
                        Ent *e;
                        const char *state;

                        d = FLD(in, t, SP_STATUS, &nl);
                        state = nl || !c->has_lk ? NULL : OidOutputFunctionCall(c->status_out, d);
                        e = state ? kv_lookup(F->kp, (Key) {0, D_SPEC, (int32) c->lk, intern(F, state)}) : NULL;
                        x->live = e && e->st == ST_T;   /* a state without a declaration row is not live */
                    }
                }
                systable_endscan(s);
                each_for (int i = 0, (i < n), (i++))
                    if (xs.v[i]->spec_st != NS_OK)
                        xs.v[i]->spec_st = NS_OK, xs.v[i]->kind = -1, xs.v[i]->live = true;  /* no row: live */
            }
            break;
        case D_INST:
            {
                static const int tab[3] = {I_GRANT, I_INH, I_IMPL};

                in = inp(F, tab[a]);
                ks[0].col = RR_TID;
                s = scan_open(F, in, 0, 1, ks);
                each_while (((t = scan_next(in, s))))
                {
                    Rule *r = read_rule(F, a, in, t);
                    GNode *x = r->tid;

                    if (!x->rows[a])
                        x->rows[a] = palloc0(sizeof(RuleList));
                    rl_push(x->rows[a], r);
                    if (a == RK_INH)
                    {
                        x->inst_ans = x->inst_ans || (r->cond && r->cond->has_answer);
                        F->inst_cycle = F->inst_cycle || (r->edge >= 0 && F->edges[r->edge]
                                                          && !F->edges[r->edge]->ancestral);
                    }
                }
                systable_endscan(s);
                each_for (int i = 0, (i < n), (i++))
                {
                    xs.v[i]->inst_ok |= 1 << a;
                    if (xs.v[i]->rows[a] && xs.v[i]->rows[a]->n > 1)
                    {
                        AZ_POLL();
                        qsort(xs.v[i]->rows[a]->v, xs.v[i]->rows[a]->n, sizeof(Rule *), rule_cmp);
                    }
                }
            }
            break;
        case D_FACT:
            in = inp(F, I_FACT);
            ks[0].col = FA_ENTITY;
            ks[1] = (KS) {FA_FACT, 0, ObjectIdGetDatum(F->e_fact.oid[a])};
            s = scan_open(F, in, 0, 2, ks);
            each_while (((t = scan_next(in, s))))
            {
                GNode *x = node_get(F, DatumGetUUIDP(FLD(in, t, FA_ENTITY, &nl)));
                Datum d = FLD(in, t, FA_VALUE, &nl);

                int32 v = nl || !x->facts ? -1 : scalar_txt(F, d);

                if (v >= 0)
                    x->facts[a] = v;
            }
            systable_endscan(s);
            break;
        case D_CAR:
            in = inp(F, I_CAR);
            ks[0] = (KS) {CA_RTYPE, 0, ObjectIdGetDatum(F->e_type.oid[b])};
            ks[1] = (KS) {CA_ROLE, 0, ObjectIdGetDatum(ro)};
            ks[2] = (KS) {CA_RID, SK_SEARCHARRAY, uuid_array(&xs)};
            if (!OidIsValid(ro))
                break;
            s = scan_open(F, in, 0, 3, ks);
            each_while (((t = scan_next(in, s))))
                read_car(F, in, t, kget(F->kd, D_CAR, fld_node(F, in, t, CA_RID)->no, a, b)->p, true);
            systable_endscan(s);
            break;
        case D_CHILD:               /* children of one type (a), full entity rows */
            ks[1] = ks[0];
            ks[0] = (KS) {E_TYPE, 0, ObjectIdGetDatum(F->e_type.oid[a])};
            ks[1].col = E_PARENT;
            fetch_scan(F, inp(F, I_ENTITY), 1, 2, ks, E_PARENT, E_ID, D_CHILD, a, b, true);
            break;
        case D_KIDS:                /* children of every type */
            ks[0].col = E_PARENT;
            fetch_scan(F, inp(F, I_ENTITY), 2, 1, ks, E_PARENT, E_ID, D_KIDS, a, b, true);
            break;
        case D_REF:                 /* a = forward (owner to target), b = the role text */
            ks[0].col = a ? RF_OWNER : RF_TARGET;
            ks[1] = (KS) {RF_ROLE, 0, CStringGetTextDatum(str_of(F, b))};
            fetch_scan(F, inp(F, I_REF), a ? 0 : 1, 2, ks, ks[0].col, a ? RF_TARGET : RF_OWNER, D_REF, a, b, false);
            break;
        case D_CSTEP:               /* direct assignments, a = forward (actor to resource), b = relation */
            ks[0].col = a ? C_ACTOR : C_RESOURCE;
            ks[1] = (KS) {C_ROLE, 0, ObjectIdGetDatum(ro)};
            if (OidIsValid(ro))
                fetch_scan(F, inp(F, I_CRED), a ? 0 : 1, 2, ks, ks[0].col, a ? C_RESOURCE : C_ACTOR, D_CSTEP, a, b, false);
            break;
        case D_HOLD:                /* holders of (resource, a) of holder type b, or of every type (b = -1) */
            ks[0].col = C_RESOURCE;
            ks[1] = (KS) {C_ROLE, 0, ObjectIdGetDatum(ro)};
            ks[2] = (KS) {C_ATYPE, 0, b >= 0 ? ObjectIdGetDatum(F->e_type.oid[b]) : 0};
            if (OidIsValid(ro))
                fetch_scan(F, inp(F, I_CRED), 1, b >= 0 ? 3 : 2, ks, C_RESOURCE, C_ACTOR, D_HOLD, a, b, false);
            break;
        case D_RANGE:               /* the holder's (a, resource type b) credentials */
            ks[0].col = C_ACTOR;
            ks[1] = (KS) {C_ROLE, 0, ObjectIdGetDatum(ro)};
            ks[2] = (KS) {C_RTYPE, 0, ObjectIdGetDatum(F->e_type.oid[b])};
            if (OidIsValid(ro))
                fetch_scan(F, inp(F, I_CRED), 2, 3, ks, C_ACTOR, C_RESOURCE, D_RANGE, a, b, false);
            break;
    }
}

static void
fetch_all(Frame *F)
{
    each_while (F->q.n)
    {
        Wl w = F->q;
        int j;

        memset(&F->q, 0, sizeof(Wl));

        AZ_POLL();
        key_sort(w.k, w.n);
        each_for (int i = 0, (i < w.n), (i = j))
        {
            /* at most FETCH_CHUNK keys per group: one scan's array stays short, so a cancel is seen between scans */
            each_for (j = i + 1, (j < w.n && j - i < FETCH_CHUNK && w.k[j].t == w.k[i].t
                 && (w.k[i].t == D_CRED || (w.k[j].a == w.k[i].a && w.k[j].b == w.k[i].b))), (j++))
                ;
            fetch_group(F, w.k + i, j - i);
        }
    }
}

/* drop the queued keys (a question decided by another alternative leaves them): their data return to unknown */
static void
wishes_drop(Frame *F)
{
    each_for (int i = 0, (i < F->q.n), (i++))
    {
        Key k = F->q.k[i];
        GNode *n = F->nodes[k.n];
        Ent *e;

        if (k.t == D_NODE)
            n->st = NS_NEW;
        else if (k.t == D_SPEC)
            n->spec_st = NS_NEW;
        else if (k.t == D_INST)
            n->inst_wish &= ~(1 << k.a);
        else if (k.t == D_FACT)
            n->facts[k.a] = FACT_UNREAD;
        else if ((e = kv_lookup(F->kd, k)) && e->st == ST_WISH)
            e->st = ST_NONE;
    }
    F->q.n = 0;
}

/* a synchronous existence probe that stops at the first row, answered once into its slot (1 no, 2 yes) */
static bool
probe_exists(Frame *F, uint8 *slot, Input *in, int ix, int nk, KS *ks, bool expiry)
{
    if (*slot == 0)
    {
        SysScanDesc s = scan_open(F, in, ix, nk, ks);
        HeapTuple t;
        bool found = false;

        each_while ((!found && (t = scan_next(in, s))))
            found = !expiry || unexpired(F, in, t);
        systable_endscan(s);
        *slot = found ? 2 : 1;
    }
    return *slot == 2;
}

static inline uint8 *
subj_slot(Frame *F, uint8 **v, int rel, int type)
{
    if (!*v)
        *v = MemoryContextAllocZero(F->cx, (F->e_rel.n + 1) * (F->e_type.n + 1));
    return &(*v)[(rel + 1) * (F->e_type.n + 1) + type + 1];
}

/* the subject holds some live (rel, resource type) credential; rel -1 = any role, type -1 = any type */
static bool
exists_cred(Frame *F, int rel, int type)
{
    KS ks[3] = {{C_ACTOR, 0, UUIDPGetDatum(&F->S->actor->id)}, {C_ROLE, 0, ObjectIdGetDatum(crole_oid(F, rel))},
                {C_RTYPE, 0, type >= 0 ? ObjectIdGetDatum(F->e_type.oid[type]) : 0}};

    if (rel >= 0 && !OidIsValid(crole_oid(F, rel)))
        return false;
    if (rel < 0)
        ks[1] = ks[2];
    return probe_exists(F, subj_slot(F, &F->S->exist, rel, type), inp(F, I_CRED), rel < 0 ? 2 : type >= 0 ? 2 : 0,
                        (rel >= 0) + (type >= 0) + 1, ks, true);
}

/* ------------------------------------------------------------------------------------------------ memo */
/* One sparse memo keyed (node, operation and subject, operand, witness); subject 0 holds actor-independent results.
 * P is never stored. A false read through a busy entry (a cycle) is tentative: it is stored only in the one pass
 * that follows a pass without progress (the least fixpoint of the open component), F->final. */

/* the fast path of the same keys: 2-bit cells in the node for the ANY witness, owned by the first subject that
 * stores one there (a single subject: every node); other keys go to the hash */
enum { C_NONE, C_BUSY, C_F, C_T };
typedef struct MH { uint64 *m; int i; Key k; } MH;

static inline int
memo_get(Frame *F, MH *h, int op, int sub, GNode *n, int a, int w)
{
    Ent *e;

    if (!n)
        n = F->S->indep;
    if (w == ANYW && a >= 0 && F->moff[op] + a < F->moff[op + 1]
        && (sub == 0 || n->msubj == sub || (n->msubj == 0 && (n->msubj = sub))))
    {
        if (!n->mem)
            n->mem = MemoryContextAllocZero(F->cx, F->mwords * sizeof(uint64));
        h->m = n->mem;
        h->i = F->moff[op] + a;
        return (h->m[h->i >> 5] >> ((h->i & 31) * 2)) & 3;
    }
    h->m = NULL;
    h->k = (Key) {n->no, MT(op, sub), a, w + 1};
    e = kput(F->km, h->k);
    return e->st == ST_T ? C_T : e->st == ST_F ? C_F : e->st == ST_BUSY ? C_BUSY : C_NONE;
}

static inline void
memo_set(Frame *F, MH *h, int c)
{
    if (h->m)
        h->m[h->i >> 5] = (h->m[h->i >> 5] & ~(UINT64CONST(3) << ((h->i & 31) * 2))) | ((uint64) c << ((h->i & 31) * 2));
    else
        kput(F->km, h->k)->st = c == C_T ? ST_T : c == C_F ? ST_F : c == C_BUSY ? ST_BUSY : ST_NONE;
}

/* declarations only (the product build has -Wdeclaration-after-statement): the lookup and its early return are a
 * GNU statement expression initializing tent0_ */
#define MEMO_OPEN(op, sub, n, a, w)                                                        \
    MH mh_;                                                                                \
    uint64 tent0_ = ({                                                                     \
        switch (memo_get(F, &mh_, (op), (sub), (n), (a), (w)))                             \
        {                                                                                  \
            case C_T: return TV_T;                                                         \
            case C_F: return TV_F;                                                         \
            case C_BUSY: F->tent++; return TV_F;                                           \
        }                                                                                  \
        memo_set(F, &mh_, C_BUSY);                                                         \
        graph_check_stack();                                                               \
        F->tent;                                                                           \
    })
#define MEMO_CLOSE(v) memo_close(F, &mh_, tent0_, (v))

static tv
memo_close(Frame *F, MH *h, uint64 tent0, tv v)
{
    memo_set(F, h, v == TV_T ? C_T : v == TV_F && (F->tent == tent0 || F->final) ? C_F : C_NONE);
    F->n_true += v == TV_T;
    return v;
}

/* ------------------------------------------------------------------------------------------------ predicates */

static tv cond_eval(Frame *F, CGroup *g, GNode *n, int w, bool na);
static tv down(Frame *F, GNode *n, int b, int w);
static tv path_of(Frame *F, int edge, GNode *n, NodeList **out);

static inline bool
in_vals(Pred *p, int32 v)
{
    each_for (int i = 0, (i < p->nvals), (i++))
        if (p->vals[i] == v)
            return true;
    return false;
}

static inline tv
tv_or(tv r, tv x)
{
    return r == TV_T || x == TV_T ? TV_T : r == TV_P || x == TV_P ? TV_P : TV_F;
}

static tv
value_in(Frame *F, Pred *p, GNode *m, int w)
{
    int32 v;
    tv r;

    switch (p->what)
    {
        case WH_TYPE:
            r = node_ok(F, m);
            return r != TV_T ? r : in_vals(p, F->type_txt[m->type]) ? TV_T : TV_F;
        case WH_KIND:
            r = node_kind(F, m, &v);
            return r != TV_T ? r : v >= 0 && in_vals(p, v) ? TV_T : TV_F;
        case WH_FACT:
            r = node_fact(F, m, p->fact, &v);
            return r != TV_T ? r : v >= 0 && in_vals(p, v) ? TV_T : TV_F;
    }
    /* A prerequisite asks for a verdict and adds no path to the selected grant. */
    r = TV_F;
    each_for (int i = 0, (i < p->nvals && r != TV_T), (i++))
        r = tv_or(r, down(F, m, p->vals[i], w));
    return r;
}

/* the predicate at the place: the node, an exact entity, or some node of a path */
static tv
pred_holds(Frame *F, Pred *p, GNode *n, int w)
{
    NodeList *l;
    tv r;

    if (p->place != PL_EDGE)
        return p->place == PL_SELF ? value_in(F, p, n, w) : p->res >= 0 ? value_in(F, p, PNODE(F, p->res), w) : TV_F;
    r = p->edge < 0 ? TV_F : path_of(F, p->edge, n, &l);
    if (r != TV_T)
        return r;
    r = TV_F;
    each_for (int i = 0, (i < l->n && r != TV_T), (i++))
        r = tv_or(r, value_in(F, p, l->v[i], w));
    return r;
}

/* AND of the group's predicates in cost order; na = only those that are not answer tests (actor independent) */
static tv
cond_eval(Frame *F, CGroup *g, GNode *n, int w, bool na)
{
    if (!g)
        return TV_T;
    if (!g->has_answer || na)
        w = ANYW, na = na && g->has_answer;
    {
        MEMO_OPEN(na ? M_CONDNA : M_COND, g->has_answer && !na ? F->s : 0, n, g->idx, w);
        tv r = TV_T;

        each_for (int i = 0, (i < g->npred && r == TV_T), (i++))
            if (!(na && g->pred[i]->what == WH_ANSWER))
                r = pred_holds(F, g->pred[i], n, w);
        return MEMO_CLOSE(r);
    }
}
#define cond_holds(F, g, n, w) cond_eval((F), (g), (n), (w), false)

/* ------------------------------------------------------------------------------------------------ paths */
/* One interpreter over the declared steps. A step runs forward from its origin side, or is walked back from its end
 * side (rev): the keyed edge direction is the operand, the candidate tests are the same. */

static tv
cand_test(Frame *F, Step *st, GNode *y)
{
    GNode *yp;
    tv r = node_ok(F, y);

    if (r != TV_T)
        return r;
    if (st->ctype >= 0 && y->type != st->ctype)
        return TV_F;
    if (st->ptype >= 0)
    {
        r = node_parent(F, y, &yp);
        if (r == TV_T)
            r = node_ok(F, yp);
        if (r != TV_T)
            return r;
        if (yp->type != st->ptype)
            return TV_F;
    }
    return cond_holds(F, st->wcond, y, ANYW);
}

static tv
add_tested(Frame *F, Step *st, GNode *y, NodeList *out)
{
    tv r = cand_test(F, st, y);

    if (r == TV_T)
        nl_add(out, y);
    return r == TV_P ? TV_P : TV_T;
}

/* the chain above x (x first with include_origin), decided as soon as its pick is decided */
static tv
step_repeat(Frame *F, Step *st, GNode *x, NodeList *out)
{
    GNode *y = x, *top = NULL;
    tv v = TV_T;

    if (!st->incl && ((v = node_parent(F, x, &y)) != TV_T || x->root))
        return v;
    each_while (true)
    {
        v = cand_test(F, st, y);
        if (v == TV_P)
            return TV_P;
        if (v == TV_T && st->pick != PK_TERMINAL)
        {
            if (st->pick != PK_TOPMOST)
                nl_add(out, y);
            if (st->pick == PK_NEAREST)
                return TV_T;
            top = y;
        }
        else if (v == TV_F && st->pick != PK_NEAREST)
        {
            if (st->pick == PK_TERMINAL)
                nl_add(out, y);
            break;                  /* each and topmost end at the first miss, terminal is the miss */
        }
        if ((v = node_ok(F, y)) != TV_T)
            return v;
        if (y->root)
        {
            if (st->pick == PK_TERMINAL)
                nl_add(out, y);     /* no miss: the self-parented boundary */
            break;
        }
        if ((v = node_parent(F, y, &y)) != TV_T)
            return v;
    }
    if (st->pick == PK_TOPMOST && top)
        nl_add(out, top);
    return TV_T;
}

static tv
step(Frame *F, Step *st, GNode *x, bool rev, NodeList *out)
{
    NodeList *l;
    GNode *p;
    tv r = TV_T, v;
    bool fwd = st->fwd != rev;

    if (st->repeat)
        return step_repeat(F, st, x, out);
    switch (st->kind)
    {
        case SK_PARENT:
            if (fwd)
            {
                v = node_parent(F, x, &p);
                if (v != TV_T || x->root)
                    return v;
                if (rev)
                    return nl_push(out, p), TV_T;
                return add_tested(F, st, p, out);
            }
            if (!rev && st->ctype < 0)
                return TV_T;
            v = rev ? list(F, D_KIDS, x, 0, 0, &l) : list(F, D_CHILD, x, st->ctype, 0, &l);
            break;
        case SK_CREATOR:
            v = node_ok(F, x);
            return v != TV_T ? v : add_tested(F, st, node_get(F, &x->creator_id), out);
        case SK_REFERENCE:
            v = list(F, D_REF, x, fwd, st->refrole, &l);
            break;
        default:
            if (st->crole < 0)
                return TV_T;
            v = list(F, D_CSTEP, x, fwd, st->crole, &l);
            break;
    }
    if (v != TV_T)
        return v;
    each_for (int i = 0, (i < l->n), (i++))
        if (rev)
            nl_push(out, l->v[i]);
        else if (add_tested(F, st, l->v[i], out) == TV_P)
            r = TV_P;
    return r;
}

/* a declared path a question needs: without its steps the model is incomplete (0A000), never an empty answer */
static EdgeProg *
edge_prog(Frame *F, int edge)
{
    EdgeProg *ep = edge >= 0 ? F->edges[edge] : NULL;

    if (!ep || ep->nvar == 0)
        ereport(ERROR, (errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
                        errmsg("unsupported authorization input: incomplete model")));
    return ep;
}

/* the endpoints of an edge from n, over every variant (actor independent, kept on the node) */
static tv
path_of(Frame *F, int edge, GNode *n, NodeList **out)
{
    EdgeProg *ep = edge_prog(F, edge);
    NodeList *res;
    bool pend = false;

    if (n->paths && n->paths[edge])
        return *out = n->paths[edge], TV_T;
    graph_check_stack();
    res = palloc0(sizeof(NodeList));
    each_for (int v = 0, (ep && v < ep->nvar), (v++))
    {
        NodeList cur = {0};
        bool vpend = false;

        if (ep->var[v].nsteps == 0)
            continue;               /* a variant number without steps */
        nl_push(&cur, n);
        each_for (int s = 0, (s < ep->var[v].nsteps && !vpend), (s++))
        {
            Step *st = &ep->var[v].steps[s];
            NodeList nxt = {0};

            each_for (int i = 0, (i < cur.n), (i++))
            {
                tv c = s == 0 ? cond_holds(F, st->ocond, cur.v[i], ANYW) : TV_T;

                if (c == TV_T)
                    c = step(F, st, cur.v[i], false, &nxt);
                vpend = vpend || c == TV_P;
            }
            cur = nxt;
        }
        pend = pend || vpend;
        each_for (int i = 0, (!vpend && i < cur.n), (i++))
            nl_add(res, cur.v[i]);
    }
    if (pend)
        return TV_P;
    if (!n->paths)
        n->paths = palloc0(F->e_edge.n * sizeof(NodeList *));
    *out = n->paths[edge] = res;
    return TV_T;
}

/* ------------------------------------------------------------------------------------------------ held */
/* Held(rel, R): a direct live credential, or one lent hop: a live principal-capable X holds (rel, R), the
 * subject holds an acting role a on X, R's winning row for X's type admits a, X's winning row for the subject's
 * type acts for it. One forward proof with two index operands for the same pairs: R's holders of X's type, or (many
 * open nodes) the subject's own principals of that type. */

static tv
car_win(Frame *F, GNode *R, int rel, int htype, Car **out)
{
    CarList *lists[2];
    GNode *rp = NULL;
    int score = -1;
    tv v = node_ok(F, R);

    *out = NULL;
    if (v != TV_T)
        return v;
    lists[0] = &F->cars[R->type * F->e_rel.n + rel];
    if ((v = car_rows(F, R, rel, &lists[1])) != TV_T)
        return v;
    if (lists[1]->n == 0 && htype >= 0)
    {
        int w = F->swin[(R->type * F->e_rel.n + rel) * F->e_type.n + htype];

        if (w != -2)
        {
            *out = w >= 0 ? &lists[0]->v[w] : NULL;     /* no resource-bound row: the type-level winner */
            return TV_T;
        }
    }
    each_for (int k = 0, (k < 2), (k++))
        each_for (int i = 0, (i < lists[k]->n), (i++))
        {
            Car *c = &lists[k]->v[i];
            int sc = (c->bound ? 2 : 0) + (c->htype >= 0 ? 1 : 0);

            if ((c->htype != -1 && c->htype != htype) || sc <= score)
                continue;
            if (!c->ptypes_null)
            {
                if (!rp && ((v = node_parent(F, R, &rp)) != TV_T || (v = node_ok(F, rp)) != TV_T))
                    return v;
                if (!bms_is_member(rp->type, c->ptypes))
                    continue;
            }
            score = sc, *out = c;
        }
    return TV_T;
}

static inline Bitmapset *
car_roles(Frame *F, Car *c, int T)
{
    return !c ? NULL : c->prole_null ? F->types[T].proles : c->prole;
}

/* X is a live principal whose winning (a, subject type) row acts for the subject */
static tv
principal(Frame *F, GNode *X, int a)
{
    Car *w;
    tv v = node_spec(F, X), u = car_win(F, X, a, F->S->actor->type, &w);

    if (v != TV_T || (v = u) != TV_T)
        return v;
    return X->live && w && w->acts_for ? TV_T : TV_F;
}

/* A small range may prove that enumerating the subject's anchors is cheaper than following the target's path. */
static bool
anchor_range(Frame *F, GNode *h, int rel, int type, NodeList *out, bool bounded)
{
    Oid role = crole_oid(F, rel);
    Input *in = inp(F, I_CRED);
    KS ks[3] = {{C_ACTOR, 0, UUIDPGetDatum(&h->id)}, {C_ROLE, 0, ObjectIdGetDatum(role)},
                {C_RTYPE, 0, ObjectIdGetDatum(F->e_type.oid[type])}};
    SysScanDesc s;
    HeapTuple row;
    int rows = 0;

    if (rel < 0)
        ks[1] = ks[2];
    s = rel < 0 || OidIsValid(role) ? scan_open(F, in, 2, rel < 0 ? 2 : 3, ks) : NULL;
    each_while ((s && out->n <= LEND_OWN_MAX && (row = scan_next(in, s))))
    {
        if (bounded && ++rows > LEND_OWN_MAX)
            break;                   /* expired rows count towards the read bound too */
        if (unexpired(F, in, row))
            nl_add(out, fld_node(F, in, row, C_RESOURCE));
    }
    if (s)
        systable_endscan(s);
    return rows <= LEND_OWN_MAX && out->n <= LEND_OWN_MAX;
}

/* the subject's (a, type T) credentials, read synchronously up to LEND_OWN_MAX + 1 live rows, or raw rows for the
 * bounded anchor probe (NULL if that probe went past the cap) */
static NodeList *
own_principals(Frame *F, int a, int T, bool bounded)
{
    Key key = {-1, MT(bounded ? M_FEWA : M_ANCH, F->s), a, T};
    Ent *e = kput(F->km, key);

    if (e->st != ST_OK)
    {
        NodeList *l = palloc0(sizeof(NodeList));

        bool few = anchor_range(F, F->S->actor, a, T, l, bounded);

        e = kput(F->km, key);
        e->st = ST_OK;
        e->p = few || !bounded ? l : NULL;
    }
    return e->p;
}

static tv
lifted(Frame *F, int rel, GNode *R)
{
    tv r = TV_F, v;
    CarList *ov;
    Bitmapset *plaus = NULL;
    int T = -1;

    if ((v = car_rows(F, R, rel, &ov)) != TV_T)
        return v;
    if (ov->n == 0)
        plaus = F->slend[R->type * F->e_rel.n + rel];   /* no resource-bound row: the types that can lend */
    each_while ((r != TV_T && (ov->n == 0 ? (T = bms_next_member(plaus, T)) >= 0 : ++T < F->e_type.n)))
    {
        Car *w;
        int a = -1;
        Bitmapset *roles;

        bool probes = F->by_anchor && F->nsubj == 1 && !F->S->probe;

        if (!F->types[T].pcap || (probes && *subj_slot(F, &F->S->exist, -1, T) == 1))
            continue;
        if ((v = car_win(F, R, rel, T, &w)) != TV_T)
        {
            r = tv_or(r, v);
            continue;
        }
        roles = car_roles(F, w, T);
        if (roles && probes && !exists_cred(F, -1, T))
            continue;               /* many open nodes: the subject acts for no principal of type T at all */
        each_while ((r != TV_T && (a = bms_next_member(roles, a)) >= 0))
        {
            NodeList *xs = probes ? own_principals(F, a, T, false) : NULL;
            bool own = xs && xs->n <= LEND_OWN_MAX;

            /* many open nodes: the subject's own principals of type T (a bounded probe, once per call); a few of them
             * are probed on R by key, else R's holders of type T are read (LEND_OWN_MAX, measured) */
            if (xs && xs->n == 0)
                continue;
            v = own ? TV_T : list(F, D_HOLD, R, rel, T, &xs);
            if (v != TV_T)
            {
                r = TV_P;
                continue;
            }
            each_for (int j = 0, (j < xs->n && r != TV_T), (j++))
            {
                GNode *X = xs->v[j];

                if (F->S->probe && !own)
                {
                    /* holders discovery: a probe's credential ask enumerates X's a-holders, so X must lend first
                     * (its own winning row, read by X's key, acts for the probe's type) */
                    v = principal(F, X, a);
                    r = tv_or(r, v == TV_T ? cred(F, a, X, F->S->actor) : v);
                    continue;
                }
                v = own ? cred(F, rel, R, X) : cred(F, a, X, F->S->actor);
                r = tv_or(r, v == TV_T ? principal(F, X, a) : v);
            }
        }
    }
    return r;
}

static tv
held(Frame *F, int rel, GNode *R)
{
    if (rel < 0 || !F->S->live)
        return TV_F;
    {
        MEMO_OPEN(M_HELD, F->s, R, rel, ANYW);
        tv r = node_ok(F, R);

        if (r == TV_T)
            r = cred(F, rel, R, F->S->actor);
        if (r == TV_F)
            r = lifted(F, rel, R);
        return MEMO_CLOSE(r);
    }
}

/* the roles a principal of type T may lend for (rel) on resources of a type, without reading a resource: a
 * resource-bound row (instance data, unknown until its resource is reached) may name any role, so any role may */
static Bitmapset *
lend_roles(Frame *F, int type, int rel, int T, bool *all)
{
    *all = true;
    return NULL;
}

/* can the subject hold rel on some resource of the type, directly or lent? Existence probes of the subject's own
 * ranges, for a single subject; type -1: cannot tell */
static bool
held_possible(Frame *F, int rel, int type)
{
    uint8 *slot;

    if (rel < 0 || !F->S->live)
        return false;
    if (F->nsubj > 1 || F->S->probe || type < 0)
        return true;
    if (*(slot = subj_slot(F, &F->S->possible, rel, type)))
        return *slot == 2;
    *slot = 2;
    if (exists_cred(F, rel, type))
        return true;
    each_for (int T = 0, (T < F->e_type.n), (T++))
    {
        bool all;
        Bitmapset *roles = F->types[T].pcap ? lend_roles(F, type, rel, T, &all) : NULL;
        int a = -1;

        if (F->types[T].pcap && all && exists_cred(F, -1, T))
            return true;
        each_while (((a = bms_next_member(roles, a)) >= 0))
            if (exists_cred(F, a, T))
                return true;
    }
    *subj_slot(F, &F->S->possible, rel, type) = 1;
    return false;
}

/* the resources of a type the subject holds rel on: candidates from its own ranges (direct, and through its
 * principals' ranges), each confirmed by the one Held proof */
static tv
anchors(Frame *F, int rel, int type, NodeList **out)
{
    Ent *e = kget(F->km, MT(M_ANCH, F->s), 0, rel, type);
    NodeList cand = {0}, *l, *xs;
    tv r = TV_T, v;

    if (e->st == ST_OK)
        return *out = e->p, TV_T;
    if (list(F, D_RANGE, F->S->actor, rel, type, &l) == TV_T)
        each_for (int i = 0, (i < l->n), (i++))
            nl_push(&cand, l->v[i]), (void) node_ok(F, l->v[i]);   /* the confirmation reads them: queued now */
    else
        r = TV_P;
    each_for (int T = 0, (T < F->e_type.n), (T++))
    {
        bool all = false;
        Bitmapset *roles = F->types[T].pcap ? lend_roles(F, type, rel, T, &all) : NULL;
        int a = -1;

        if (!F->types[T].pcap || !exists_cred(F, -1, T))
            continue;               /* the subject acts for no principal of type T */
        if (all)
            each_for (int x = 0, (x < F->e_rel.n), (x++))
                roles = bms_add_member(roles, x);
        each_while (((a = bms_next_member(roles, a)) >= 0))
        {
            if (!exists_cred(F, a, T))
                continue;
            if ((v = list(F, D_RANGE, F->S->actor, a, T, &xs)) != TV_T)
            {
                r = TV_P;
                continue;
            }
            each_for (int j = 0, (j < xs->n), (j++))
                if ((v = list(F, D_RANGE, xs->v[j], rel, type, &l)) != TV_T)
                    r = TV_P;
                else
                    each_for (int q = 0, (q < l->n), (q++))
                        nl_push(&cand, l->v[q]);
        }
    }
    if (r != TV_T)
        return r;
    nl_uniq(F, &cand);
    l = palloc0(sizeof(NodeList));
    each_for (int i = 0, (i < cand.n), (i++))
        if ((v = held(F, rel, cand.v[i])) == TV_T)
            nl_push(l, cand.v[i]);
        else if (v == TV_P)
            r = TV_P;
    if (r != TV_T)
        return r;
    e = kget(F->km, MT(M_ANCH, F->s), 0, rel, type);
    e->st = ST_OK;
    return *out = e->p = l, TV_T;
}

/* Collect direct and one-hop lending candidates; Held still decides which ones count. */
static NodeList *
few_anchors(Frame *F, int rel, int type)
{
    Key key = {0, MT(M_FEWA, F->s), rel, type};
    Ent *entry = kput(F->km, key);
    NodeList *l;
    bool few;

    if (entry->st == ST_OK)
        return entry->p;
    l = palloc0(sizeof(NodeList));
    few = anchor_range(F, F->S->actor, rel, type, l, true);
    each_for (int T = 0, (few && T < F->e_type.n), (T++))
        if (F->types[T].pcap && *subj_slot(F, &F->S->exist, -1, T) != 1)
        {
            NodeList *xs = own_principals(F, -1, T, true); /* an overlay may lend through any acting role */

            few = xs != NULL;
            each_for (int j = 0, (few && j < xs->n), (j++))
                few = anchor_range(F, xs->v[j], rel, type, l, true);
        }
    entry = kput(F->km, key);
    entry->st = ST_OK;
    return entry->p = few ? l : NULL;
}

/* the direction of a cross-tree path by cost: walked back from the subject's direct anchors when they are few against
 * the open targets (a bounded synchronous count, once per call), else forward from each node */
static bool
reverse_pays(Frame *F, int rel, int type)
{
    uint8 *slot = subj_slot(F, &F->S->reverse, rel, type);

    if (*slot == 0)
    {
        Input *in = inp(F, I_CRED);
        KS ks[3] = {{C_ACTOR, 0, UUIDPGetDatum(&F->S->actor->id)}, {C_ROLE, 0, ObjectIdGetDatum(crole_oid(F, rel))},
                    {C_RTYPE, 0, ObjectIdGetDatum(F->e_type.oid[type])}};
        int lim = F->n_targets / REV_RATIO, n = 0;
        SysScanDesc s = OidIsValid(crole_oid(F, rel)) ? scan_open(F, in, 2, 3, ks) : NULL;
        HeapTuple t;

        each_while ((s && n <= lim && (t = scan_next(in, s))))
            n++;
        if (s)
            systable_endscan(s);
        *slot = n <= lim ? 2 : 1;
    }
    return *slot == 2;
}

/* a cross-tree Held criterion this call walks back from the subject's anchors */
static bool
walked_back(Frame *F, Crit *c)
{
    uint8 *w;

    if (!F->by_anchor || c->anchor < 0)
        return false;
    if (!F->S->walk)
        F->S->walk = MemoryContextAllocZero(F->cx, Max(F->ncrit, 1));
    w = &F->S->walk[c->idx];
    if (*w == 0)
        *w = reverse_pays(F, c->rel, c->anchor) ? 2 : 1;
    return *w == 2;
}

/* the origins whose path over c's edge meets one of the subject's anchors: the path walked back once per call */
static tv
reach(Frame *F, Crit *c, int type, GNode *n)
{
    Key rk = {0, MT(M_REACH, F->s), c->idx, 0}, ik = {n->no, MT(M_RIN, F->s), c->idx, 0};
    Ent *e = kput(F->km, rk);
    EdgeProg *ep = edge_prog(F, c->edge);
    NodeList *an;
    tv r;

    if (e->st == ST_OK)
        return kv_lookup(F->km, ik) ? TV_T : TV_F;
    if (e->st == ST_WISH && e->i == F->n_pass)
        return TV_P;                /* walked once this pass already: its keys are queued */
    e->st = ST_WISH;
    e->i = F->n_pass;
    if ((r = anchors(F, c->rel, type, &an)) != TV_T)
        return r;
    each_for (int v = 0, (v < ep->nvar), (v++))
    {
        NodeList cur = {0};

        each_for (int i = 0, (ep->var[v].nsteps && i < an->n), (i++))
            nl_push(&cur, an->v[i]);
        each_for (int s = ep->var[v].nsteps - 1, (s >= 0 && cur.n), (s--))
        {
            Step *st = &ep->var[v].steps[s];
            NodeList prev = {0};

            each_for (int i = 0, (i < cur.n), (i++))
            {
                tv t = cand_test(F, st, cur.v[i]);

                if (t == TV_T)
                    t = step(F, st, cur.v[i], true, &prev);
                r = t == TV_P ? TV_P : r;
            }
            nl_uniq(F, &prev);
            cur = prev;
        }
        each_for (int i = 0, (i < cur.n && r == TV_T), (i++))
        {
            tv t = cond_holds(F, ep->var[v].steps[0].ocond, cur.v[i], ANYW);

            if (t == TV_P)
                r = TV_P;
            else if (t == TV_T)
                kget(F->km, MT(M_RIN, F->s), cur.v[i]->no, c->idx, 0)->st = ST_T;
        }
    }
    if (r != TV_T)
        return r;
    kput(F->km, rk)->st = ST_OK;
    return kv_lookup(F->km, ik) ? TV_T : TV_F;
}

/* ------------------------------------------------------------------------------------------------ criteria */

static tv
type_ok(Frame *F, GNode *x, int rtype)
{
    tv v = rtype < 0 ? TV_T : node_ok(F, x);

    return v != TV_T || rtype < 0 ? v : x->type == rtype ? TV_T : TV_F;
}

static tv
crit_match(Frame *F, Crit *c, GNode *n)
{
    Subj *S = F->S;
    NodeList *l, one = {0, 1, NULL};
    GNode *x;
    tv r = TV_F, v;
    EdgeProg *e = c->edge >= 0 ? F->edges[c->edge] : NULL;

    if (F->sm_filter && !bms_is_member(c->sm, F->sm_filter))
        return TV_F;
    if (F->holders && S->probe && c->sm == SM_IDENT && c->mode == MO_ANY)
        ereport(ERROR, (errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
                        errmsg("holders: a reached identity criterion names no entity (any actor of a type)")));
    if (F->holders && S->probe && c->mode == MO_EDGE && e && e->fwd_cred)
        ereport(ERROR, (errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
                        errmsg("holders: a reached criterion's path reads the credentials an actor holds elsewhere")));
    if (c->sm == SM_AUD)
        return c->aud >= 0 && bms_is_member(c->aud, S->aud) ? TV_T : TV_F;
    if (c->sm < 0 || !S->live || (c->sm == SM_HELD && c->rel < 0))
        return TV_F;
    if (c->sm == SM_IDENT && c->mode == MO_ANY)
        return S->actor->type == c->rtype ? TV_T : TV_F;
    if (c->sm == SM_HELD && c->mode == MO_EDGE && e && !e->chain)
    {
        /* a path that leaves the node's chain: no anchor to walk to, or (many open nodes) walked back */
        int t = c->rtype >= 0 ? c->rtype : e->anchor_type;

        if (!held_possible(F, c->rel, t))
            return TV_F;
        if (walked_back(F, c))
            return reach(F, c, t, n);
        if (!F->holders && !S->probe && !F->proof && c->anchor >= 0 && e->nvar == 1
            && e->var[0].nsteps == 1 && e->var[0].steps[0].kind == SK_CREDENTIAL
            && (l = few_anchors(F, c->rel, t)))
        {
            Step *st = &e->var[0].steps[0];

            if (!l->n || st->crole < 0)
                return TV_F;
            if ((v = cond_holds(F, st->ocond, n, ANYW)) != TV_T)
                return v;
            each_for (int i = 0, (i < l->n && r != TV_T), (i++))
            {
                x = l->v[i];
                v = cand_test(F, st, x);
                if (v == TV_T)
                    v = held(F, c->rel, x);
                r = tv_or(r, v == TV_T ? cred(F, st->crole, st->fwd ? x : n, st->fwd ? n : x) : v);
            }
            return r;
        }
    }
    if (c->mode == MO_EDGE)
    {
        if ((v = c->edge < 0 ? TV_F : path_of(F, c->edge, n, &l)) != TV_T)
            return v;
    }
    else
    {
        x = c->mode == MO_SELF ? n : c->mode == MO_EXACT && c->res >= 0 ? PNODE(F, c->res) : NULL;
        one.v = &x;
        one.n = x != NULL;
        l = &one;
    }
    each_for (int i = 0, (i < l->n && r != TV_T), (i++))
    {
        if (c->sm == SM_HELD)
        {
            v = type_ok(F, l->v[i], c->rtype);
            r = tv_or(r, v == TV_T ? held(F, c->rel, l->v[i]) : v);
        }
        else if (S->probe)
            nl_push(&F->asked_ident, l->v[i]);   /* the probe is nobody: record whom it is compared with */
        else if (l->v[i] == S->actor)
            r = type_ok(F, S->actor, c->rtype);
    }
    return r;
}

/* Crit(c, n) = match ∧ every required leaf at n ∧ the criterion's condition at n, witness c */
static tv
crit_holds(Frame *F, Crit *c, GNode *n)
{
    MEMO_OPEN(M_CRIT, F->s, c->indep ? NULL : n, c->idx, ANYW);
    tv r = crit_match(F, c, n);

    each_for (int i = 0, (i < c->nreq && r == TV_T), (i++))
        r = crit_holds(F, c->req[i], n);
    if (r == TV_T)
        r = cond_holds(F, c->cond, n, c->idx);
    return MEMO_CLOSE(r);
}

/* ------------------------------------------------------------------------------------------------ rules and verdict */

/* a row applies at n: by type with an optional kind, or by target_id with every given axis */
static tv
applies(Frame *F, Rule *r, GNode *n)
{
    int32 k;
    tv v;

    if (r->tid && r->tid != n)
        return TV_F;
    if (r->ttype >= 0 && (v = node_ok(F, n)) != TV_T)
        return v;
    if (r->ttype >= 0 && n->type != r->ttype)
        return TV_F;
    if (r->tkind < 0)
        return TV_T;
    v = node_kind(F, n, &k);
    return v != TV_T ? v : k == r->tkind ? TV_T : TV_F;
}

static tv base(Frame *F, GNode *n, int b);
static tv proof_base(Frame *F, GNode *n, int b);
static tv proof_down(Frame *F, GNode *n, int b, int w);

static void
proof_extend(Proofs *proof, List *source, const GNode *node, const Rule *implication)
{
    ListCell *cell;

    each(cell, source)
    {
        const Proof *prior = lfirst(cell);
        Proof *p = palloc(sizeof(Proof));

        *p = *prior;
        if (node)
            p->node = node, p->source = prior, p->depth++;
        if (implication)
            p->implication = implication;
        proof->bag = lappend(proof->bag, p);
    }
}

/* A positive alternative settles an ordinary OR. In an inspection, a pending
 * alternative might still add a proof to an already established verdict. */
static inline tv
proof_or(tv left, tv right)
{
    return left == TV_P || right == TV_P ? TV_P : tv_or(left, right);
}

/* a criterion the subject can match nowhere: audience, identity or role it cannot have (its required leaves too) */
static bool
crit_dead(Frame *F, Crit *c, int ttype)
{
    Subj *S = F->S;

    if (c->sm < 0 || (F->sm_filter && !bms_is_member(c->sm, F->sm_filter)))
        return true;
    each_for (int i = 0, (i < c->nreq), (i++))
        if (crit_dead(F, c->req[i], ttype))
            return true;
    if (c->sm == SM_AUD)
        return c->aud < 0 || !bms_is_member(c->aud, S->aud);
    if (!S->live)
        return true;
    if (c->sm == SM_IDENT)
        return (c->rtype >= 0 && c->rtype != S->actor->type) || (c->mode == MO_EXACT && !S->probe
                                                                  && (c->res < 0 || PNODE(F, c->res) != S->actor))
            || (c->mode == MO_SELF && ttype != S->actor->type);
    return c->rel < 0 || (c->anchor >= 0 && !held_possible(F, c->rel, c->anchor));
}

/* the type-level grants of (type, privilege) that can fire for the subject, once per call */
static RuleList *
live_grants(Frame *F, int type, int p)
{
    RuleList *all = &F->grants[type * F->e_priv.n + p], **slot;

    if (!F->S->lgr)
        F->S->lgr = MemoryContextAllocZero(F->cx, F->e_type.n * F->e_priv.n * sizeof(RuleList *));
    slot = &F->S->lgr[type * F->e_priv.n + p];
    if (!*slot)
    {
        *slot = MemoryContextAllocZero(F->cx, sizeof(RuleList));
        each_for (int i = 0, (i < all->n), (i++))
            if (!crit_dead(F, all->v[i]->c, type))
                rl_push(*slot, all->v[i]);
    }
    return *slot;
}

/* One ordered iterator: the type's rows and n's overrides merged in cost order, OR stopped at the first T and before
 * the first row of a class past a pending alternative. Grants (casc: cascading rows only, w: their criterion) or
 * implications of privilege p. */
/* Specialize the shared rule loops at their two call sites so ordinary verdicts
 * do not test for a proof collector on each rule or inherited alternative. */
static inline __attribute__((always_inline)) tv
rule_alternatives(Frame *F, int k, GNode *n, int p, bool casc, int w, bool collect)
{
    RuleList *a = k == RK_GRANT && F->n_targets >= BY_ANCHOR_NODES ? live_grants(F, n->type, p)     /* many nodes */
        : &(k == RK_GRANT ? F->grants : F->impls)[n->type * F->e_priv.n + p], *b = n->rows[k];
    bool loaded = n->inst_ok & (1 << k);
    tv r = TV_F, v;
    int pcls = INT_MAX;
    bool skipped = false;
    Proofs *proof = collect ? F->proof : NULL;
    int j = 0;

    each_for (int i = 0, (i < a->n || (b && j < b->n)), )
    {
        Rule *g = b && j < b->n && (i >= a->n || b->v[j]->cost < a->v[i]->cost) ? b->v[j++] : a->v[i++];

        int cls;

        if (g->priv != p || (casc && !g->cascade) || (w != ANYW && g->c->idx != w)
            || (k == RK_GRANT && F->sm_grant && !bms_is_member(g->c->sm, F->sm_grant)))
            continue;
        cls = g->cost_rev < g->cost && g->c && walked_back(F, g->c) ? g->cost_rev : g->cost;
        if (cls > pcls)
        {
            skipped = true;
            continue;
        }
        v = applies(F, g, n);
        if (v == TV_T && k == RK_GRANT && F->S->probe)
            v = cond_holds(F, g->cond, n, g->c->idx);   /* holders: a criterion is reached only where its grant applies */
        if (v == TV_T)
            v = k == RK_GRANT ? crit_holds(F, g->c, n) : cond_holds(F, g->cond, n, ANYW);
        if (collect && v == TV_T && k == RK_IMPL)
        {
            List *outer = proof->bag, *nested;

            proof->bag = NIL;
            v = proof_base(F, n, g->source);
            nested = proof->bag;
            proof->bag = outer;
            if (v == TV_T)
                proof_extend(proof, nested, NULL, g);
        }
        else if (v == TV_T)
            v = k == RK_GRANT ? cond_holds(F, g->cond, n, g->c->idx) : base(F, n, g->source);
        if (v == TV_T)
        {
            if (!collect)
                return TV_T;
            if (k == RK_GRANT)
            {
                Proof *p = palloc(sizeof(Proof));

                *p = (Proof) {g, NULL, n, NULL, 1};
                proof->bag = lappend(proof->bag, p);
            }
        }
        if (v == TV_P)
            r = TV_P, pcls = Min(pcls, cls);
        else if (collect)
            r = proof_or(r, v);
    }
    /* n's overrides are read only when no type row was deferred behind a pending cheaper class */
    return loaded || skipped || inst_rows(F, n, k, &b) == TV_T ? r : TV_P;
}

static tv
rules_or(Frame *F, int k, GNode *n, int p, bool casc, int w)
{
    return rule_alternatives(F, k, n, p, casc, w, false);
}

/* inheritance: some applicable row not excluding b, its condition at n, a source on its edge that hands b down */
static inline __attribute__((always_inline)) tv
inherit_rows(Frame *F, GNode *n, int b, int w, bool collect)
{
    RuleList *lists[2] = {&F->types[n->type].inh, n->rows[RK_INH]};
    bool loaded = n->inst_ok & (1 << RK_INH);
    tv r = TV_F;

    each_for (int k = 0, (k < 2 && (collect || r != TV_T)), (k++))
        each_for (int i = 0, (lists[k] && i < lists[k]->n && (collect || r != TV_T)), (i++))
        {
            Rule *row = lists[k]->v[i];
            NodeList *src;
            tv v;

            if (bms_is_member(b, row->excl) || row->edge < 0)
                continue;
            v = applies(F, row, n);
            if (v == TV_T)
                v = cond_holds(F, row->cond, n, ANYW);
            if (v == TV_T && (v = path_of(F, row->edge, n, &src)) == TV_T)
            {
                v = TV_F;
                each_for (int j = 0, (j < src->n && (collect || v != TV_T)), (j++))
                {
                    if (collect)
                    {
                        List *outer = F->proof->bag, *nested;
                        tv from;

                        F->proof->bag = NIL;
                        from = proof_down(F, src->v[j], b, w);
                        nested = F->proof->bag;
                        F->proof->bag = outer;
                        if (from == TV_T)
                            proof_extend(F->proof, nested, n, NULL);
                        v = proof_or(v, from);
                    }
                    else
                        v = tv_or(v, down(F, src->v[j], b, w));
                }
            }
            r = collect ? proof_or(r, v) : tv_or(r, v);
        }
    if ((collect || r != TV_T) && !loaded && inst_rows(F, n, RK_INH, &lists[1]) == TV_P)
        r = TV_P;
    return r;
}

static tv
inherits(Frame *F, GNode *n, int b, int w)
{
    MEMO_OPEN(M_INH, F->s, n, b, w);

    return MEMO_CLOSE(inherit_rows(F, n, b, w, false));
}

static tv
proof_grant_or_inherit(Frame *F, GNode *n, int b, int w, bool cascade)
{
    tv r = rule_alternatives(F, RK_GRANT, n, b, cascade, w, true);

    return proof_or(r, inherit_rows(F, n, b, w, true));
}

static tv
proof_base(Frame *F, GNode *n, int b)
{
    Proofs *proof = F->proof;
    BaseProof *entry = &proof->base[b];
    uint64 tentative = F->tent;
    tv result;

    /* A direct question and implications on the same target reuse stable base proofs.
     * The proof producer has one subject, and no open or tentative answer is cached. */
    if (proof->base_target != n)
    {
        memset(proof->base, 0, F->e_priv.n * sizeof(BaseProof));
        proof->base_target = n;
    }
    if (entry->state == ST_T)
    {
        proof->bag = list_copy(entry->bag);
        return TV_T;
    }
    if (entry->state == ST_F)
        return TV_F;
    result = proof_grant_or_inherit(F, n, b, ANYW, false);
    if (result != TV_P && F->tent == tentative)
    {
        entry->state = result == TV_T ? ST_T : ST_F;
        if (result == TV_T)
            entry->bag = list_copy(proof->bag);
    }
    return result;
}

static tv
proof_down(Frame *F, GNode *n, int b, int w)
{
    Proofs *proof = F->proof;
    Key key = {n->no, F->s, b, w};
    Ent *entry;
    List *outer, *nested;
    tv result = node_ok(F, n);
    uint64 tentative = F->tent;

    if (result != TV_T)
        return result;
    entry = kput(proof->down, key);
    if (entry->st == ST_BUSY)
    {
        F->tent++;
        return TV_F;
    }
    if (entry->st == ST_F)
        return TV_F;
    if (entry->st == ST_T)
    {
        proof->bag = list_concat(proof->bag, entry->p);
        return TV_T;
    }
    entry->st = ST_BUSY;
    outer = proof->bag;
    proof->bag = NIL;
    graph_check_stack();
    result = proof_grant_or_inherit(F, n, b, w, true);
    nested = proof->bag;
    proof->bag = outer;
    entry = kput(proof->down, key);
    entry->st = ST_NONE;
    if (result == TV_P || (F->tent != tentative && !F->final))
        return TV_P;
    entry->st = result == TV_T ? ST_T : ST_F;
    entry->p = nested;
    if (result == TV_T)
    {
        F->n_true++;
        proof->bag = list_concat(proof->bag, nested);
    }
    return result;
}

/* Down(n, b, w): the only verdict that flows; w = the criterion of the cascading grant that started it, or ANY */
static tv
down(Frame *F, GNode *n, int b, int w)
{
    tv v = node_ok(F, n);

    if (v != TV_T)
        return v;
    {
        MEMO_OPEN(M_DOWN, F->s, n, b, w);
        tv r = rules_or(F, RK_GRANT, n, b, true, w);

        return MEMO_CLOSE(r == TV_T ? r : tv_or(r, inherits(F, n, b, w)));
    }
}

static tv
base(Frame *F, GNode *n, int b)
{
    tv r = rules_or(F, RK_GRANT, n, b, false, ANYW);

    return r == TV_T ? r : tv_or(r, inherits(F, n, b, ANYW));
}

/* every eligibility row matching the subject and the target holds at the target */
static tv
eligible(Frame *F, GNode *n)
{
    RuleList *l = &F->types[n->type].elig;
    tv r = TV_T;

    each_for (int i = 0, (i < l->n && r != TV_F), (i++))
    {
        Rule *e = l->v[i];
        int32 k;
        tv v = TV_T;

        if (e->stype >= 0 && e->stype != F->S->actor->type)
            continue;
        if (e->skind >= 0 && (v = node_kind(F, F->S->actor, &k)) == TV_T && k != e->skind)
            continue;
        if (v == TV_T && e->tkind >= 0 && (v = node_kind(F, n, &k)) == TV_T && k != e->tkind)
            continue;
        if (v == TV_T)
            v = crit_holds(F, e->c, n);
        r = v == TV_F ? TV_F : v == TV_P ? TV_P : r;
    }
    return r;
}

/* Answer(n, p): the ceiling, Base or a one-pass implication over Base, then eligibility */
static inline __attribute__((always_inline)) tv
answer(Frame *F, GNode *n, int p, bool collect)
{
    TypeCfg *c;
    tv v = node_ok(F, n);

    if (v != TV_T)
        return v;
    c = &F->types[n->type];
    if (!c->ceil_null && !bms_is_member(p, c->ceil))
        return TV_F;
    if (collect)
    {
        tv r = proof_base(F, n, p);

        r = proof_or(r, rule_alternatives(F, RK_IMPL, n, p, false, ANYW, true));
        return r == TV_T ? eligible(F, n) : r;
    }
    {
        MEMO_OPEN(M_ANS, F->s, n, p, ANYW);
        tv r = base(F, n, p);

        if (r != TV_T)
            r = tv_or(r, rules_or(F, RK_IMPL, n, p, false, ANYW));
        return MEMO_CLOSE(r == TV_T ? eligible(F, n) : r);
    }
}

/* Verdict = mask ∧ Answer (a listed resource covers its descendants, {} admits none) */
static inline __attribute__((always_inline)) tv
verdict(Frame *F, GNode *n, int p, bool collect)
{
    Subj *S = F->S;
    GNode *x = n;
    tv v;

    if (S->refused || (S->mask && !S->mask_all && !bms_is_member(p, S->mask_privs)))
        return TV_F;
    each_while (S->mask && !S->mask_res_null)
    {
        if (S->mask_set && uset_lookup(S->mask_set, x->id))
            return answer(F, n, p, collect);
        if ((v = node_ok(F, x)) != TV_T)
            return v;
        if (x->root)
            return TV_F;
        if ((v = node_parent(F, x, &x)) != TV_T)
            return v;
    }
    return answer(F, n, p, collect);
}

/* ----------------------------------------------------------------------------------------- validation */
/* The validation closure: the questions' targets and the exact answer-test resources, closed under the answer-test
 * edges and the potential inheritance sources (actor independent). On it, per subject, the complete applicable edges
 * of every node that can carry a duplicate, and a cycle check when an edge can leave the strict ancestors. */

static void
refuse(Frame *F, bool own, const char *msg)
{
    char *who;

    if (!own || !F->S->soft)
        ereport(ERROR, (errcode(ERRCODE_FEATURE_NOT_SUPPORTED), errmsg("%s", msg)));
    if (F->S->refused)
        return;
    F->S->refused = true;
    F->n_refused++;
    who = DatumGetCString(DirectFunctionCall1(uuid_out, UUIDPGetDatum(&F->S->actor->id)));
    ereport(LOG, (errmsg("authorization candidate %s denied: refused by its own data: %s", who, msg)));
}

/* the applicable inheritance sources of n, complete, with the duplicate check */
static tv
edges_complete(Frame *F, GNode *n, NodeList **out)
{
    bool own = F->types[n->type].inh_ans || n->inst_ans;    /* an answer-tested row: the subject's own edges */
    Key k = {n->no, MT(M_EDGES, own ? F->s : 0), 0, 0};
    Ent *e = kv_lookup(F->km, k);
    RuleList *lists[2] = {&F->types[n->type].inh, NULL};
    NodeList *srcs;
    uint64 t0 = F->tent;
    bool pend = false;

    if (e && e->p)
        return *out = e->p, TV_T;
    if (inst_rows(F, n, RK_INH, &lists[1]) == TV_P)
        return TV_P;
    srcs = palloc0(sizeof(NodeList));
    each_for (int k = 0, (k < 2), (k++))
        each_for (int i = 0, (lists[k] && i < lists[k]->n), (i++))
        {
            Rule *row = lists[k]->v[i];
            NodeList *src, mine = {0};
            tv v = row->edge < 0 ? TV_F : applies(F, row, n);

            if (v == TV_T)
                v = cond_holds(F, row->cond, n, ANYW);
            if (v == TV_T)
                v = path_of(F, row->edge, n, &src);
            pend = pend || v == TV_P;
            if (v != TV_T)
                continue;
            each_for (int j = 0, (j < src->n), (j++))
                nl_add(&mine, src->v[j]);
            each_for (int j = 0, (j < mine.n), (j++))
                each_for (int x = 0, (x < srcs->n), (x++))
                    if (srcs->v[x] == mine.v[j])
                        refuse(F, own, "unsupported authorization input: incomplete model");   /* a duplicate applicable source */
            each_for (int j = 0, (j < mine.n), (j++))
                nl_push(srcs, mine.v[j]);
        }
    if (pend || (F->tent != t0 && !F->final))
        return TV_P;
    F->S->own_edges = F->S->own_edges || own;
    kput(F->km, k)->p = srcs;
    return *out = srcs, TV_T;
}

static void
clos_add(Frame *F, GNode *n)
{
    if (n->clos != F->phase * 2 && n->clos != F->phase * 2 + 1)
        n->clos = F->phase * 2, nl_push(&F->clos, n);
}

/* the actor-independent part of a closure node: answer-test edges and potential inheritance sources */
static tv
clos_node(Frame *F, GNode *n)
{
    tv r = TV_T, v = node_ok(F, n);
    NodeList *l;
    RuleList *lists[2] = {NULL, NULL};

    if (v != TV_T)
        return v == TV_F ? TV_T : v;
    each_for (int i = 0, (i < F->nans_edges), (i++))
        if ((v = path_of(F, F->ans_edges[i], n, &l)) == TV_P)
            r = TV_P;
        else
            each_for (int j = 0, (j < l->n), (j++))
                clos_add(F, l->v[j]);
    lists[0] = &F->types[n->type].inh;
    if (inst_rows(F, n, RK_INH, &lists[1]) == TV_P)
        return TV_P;
    each_for (int k = 0, (k < 2), (k++))
        each_for (int i = 0, (lists[k] && i < lists[k]->n), (i++))
        {
            Rule *row = lists[k]->v[i];

            if (row->edge < 0 || (F->parent_closure && F->edges[row->edge] && F->edges[row->edge]->ancestral))
                continue;           /* its sources are ancestors, already in the closure */
            v = applies(F, row, n);
            if (v == TV_T)
                v = cond_eval(F, row->cond, n, ANYW, true);
            if (v == TV_T)
                v = path_of(F, row->edge, n, &l);
            if (v == TV_P)
                r = TV_P;
            each_for (int j = 0, (v == TV_T && j < l->n), (j++))
                clos_add(F, l->v[j]);
        }
    return r;
}

/* a pass over the closure; true while open */
static bool
closure_pass(Frame *F)
{
    bool open = false;

    if (F->inst_cycle && !F->risk_seen)
        F->risk_seen = true, F->clos_from = F->cyc_from = 0;    /* every node's edges are needed now */
    each_for (int i = F->clos_from, (i < F->clos.n), (i++))
    {
        GNode *n = F->clos.v[i];
        bool pend = false;

        if (n->clos == F->phase * 2)
        {
            if (clos_node(F, n) == TV_P)
                pend = true;
            else
                n->clos = F->phase * 2 + 1;
        }
        each_for (int s = F->first_subj, (!pend && n->st == NS_OK && s <= F->nsubj
             && (F->cycle_risk || F->inst_cycle || F->types[n->type].risky || n->rows[RK_INH])), (s++))
        {
            NodeList *l;

            F->S = &F->subj[F->s = s];
            pend = F->S->active && !F->S->refused && edges_complete(F, n, &l) == TV_P;
        }
        if (!open && !pend && i == F->clos_from)
            F->clos_from = i + 1;
        open = open || pend;
    }
    return open;
}

/* a closure of its own: the next phase */
static void
phase_new(Frame *F)
{
    F->phase++;
    F->clos.n = F->clos_from = F->cyc_from = 0;
    each_for (int s = F->first_subj, (s <= F->nsubj), (s++))
        F->subj[s].seen = false;
}

static bool
cycle_from(Frame *F, GNode *n)
{
    Ent *e = kget(F->km, MT(M_CYC, F->s), n->no, 0, 0);
    NodeList *l;

    if (e->st != ST_NONE)
        return e->st == ST_BUSY;
    e->st = ST_BUSY;
    if (n->st == NS_OK && edges_complete(F, n, &l) == TV_T)
        each_for (int i = 0, (i < l->n), (i++))
            if (cycle_from(F, l->v[i]))
                return true;
    kget(F->km, MT(M_CYC, F->s), n->no, 0, 0)->st = ST_T;
    return false;
}

/* ------------------------------------------------------------------------------------------------ the answer loop */

/* passes over the open questions and the closure until every one is decided; the queued keys are read set-wise
 * between passes */
static inline __attribute__((always_inline)) void
run_checks(Frame *F, Q *q, int nq, bool collect)
{
    F->final = false;
    each_for (int s = F->first_subj, (s <= F->nsubj), (s++))
        F->subj[s].active = false;
    each_for (int i = 0, (i < nq), (i++))
        clos_add(F, q[i].n), F->subj[q[i].s].active = true;
    each_for (int s = F->first_subj, (s <= F->nsubj), (s++))
        if (F->subj[s].active && !F->subj[s].seen)
            F->subj[s].seen = true, F->clos_from = F->cyc_from = 0;   /* a subject new to the closure */
    each_for (int i = 0, (i < F->nans_exact), (i++))
        clos_add(F, PNODE(F, F->ans_exact[i]));
    each_while (true)
    {
        int64 t0 = F->n_true;
        bool open;

        F->n_pass++;
        open = closure_pass(F);
        each_for (int i = 0, (i < nq), (i++))
        {
            uint64 tent0 = F->tent;
            tv v;

            if (q[i].st != ST_NONE)
                continue;
            F->S = &F->subj[F->s = q[i].s];
            if (collect)
                F->proof->bag = NIL;
            v = verdict(F, q[i].n, q[i].p, collect);
            if (collect ? v != TV_P && (F->tent == tent0 || F->final)
                        : v == TV_T || (v == TV_F && (F->tent == tent0 || F->final)))
            {
                q[i].st = v == TV_T ? ST_T : ST_F;
                if (collect && v == TV_T)
                    F->proof->answers[i] = F->proof->bag;
            }
            else
                open = true;
        }
        if (!open)
            break;
        if (F->q.n || F->n_true > t0)
            F->final = false, fetch_all(F);
        else if (F->final)
            elog(ERROR, "graph evaluator made no progress");
        else
            F->final = true;        /* least fixpoint of the open component: its falsities are final next pass */
    }
    wishes_drop(F);
    each_for (int s = F->first_subj, (s <= F->nsubj), (s++))
    {
        F->S = &F->subj[F->s = s];
        each_for (int i = F->cyc_from, (F->S->active && !F->S->refused && (F->cycle_risk || F->inst_cycle) && i < F->clos.n), (i++))
            if (cycle_from(F, F->clos.v[i]))
                refuse(F, F->S->own_edges, "cyclic inheritance source");
    }
    F->cyc_from = F->clos.n;
    each_for (int i = 0, (i < nq), (i++))
        if (F->subj[q[i].s].refused)
            q[i].st = ST_F;
}

static void
run(Frame *F, Q *q, int nq)
{
    run_checks(F, q, nq, false);
}

/* ------------------------------------------------------------------------------------------------ subjects and admission */

static int
subj_new(Frame *F, GNode *actor)
{
    if (F->nsubj + 1 >= F->capsubj)
    {
        F->capsubj = Max(8, F->capsubj * 2);
        F->subj = F->subj ? repalloc(F->subj, F->capsubj * sizeof(Subj)) : palloc(F->capsubj * sizeof(Subj));
    }
    F->nsubj++;
    memset(&F->subj[F->nsubj], 0, sizeof(Subj));
    F->subj[F->nsubj].actor = actor;
    F->subj[F->nsubj].indep = MemoryContextAllocZero(F->cx, sizeof(GNode));
    F->subj[F->nsubj].indep->msubj = F->nsubj;
    F->subj[F->nsubj].live = true;
    F->S = &F->subj[F->s = F->nsubj];
    return F->nsubj;
}

static Bitmapset *
class_aud(Frame *F, int type, int32 kind)
{
    TypeCfg *c = &F->types[type];

    each_for (int i = 0, (i < c->nkaud), (i++))
        if (kind >= 0 && c->kaud_kind[i] == kind)
            return c->kaud_set[i];
    return c->nkaud ? NULL : c->aud;
}

/* (actor, live, audiences[], mask) */
static void
subject_load(Frame *F, Datum sd)
{
    HeapTupleHeader h = DatumGetHeapTupleHeader(sd);
    bool nl, ml;
    Datum a = GetAttributeByNum(h, 1, &nl), m;
    Subj *S;

    if (nl)
        ereport(ERROR, (errcode(ERRCODE_INSUFFICIENT_PRIVILEGE), errmsg("unknown actor")));
    subj_new(F, node_get(F, DatumGetUUIDP(a)));
    S = F->S;
    S->live = DatumGetBool(GetAttributeByNum(h, 2, &ml)) && !ml;
    a = GetAttributeByNum(h, 3, &nl);
    S->aud = nl ? NULL : enumset(a, &F->e_aud);
    m = GetAttributeByNum(h, 4, &ml);
    if (!ml)
    {
        HeapTupleHeader mh = DatumGetHeapTupleHeader(m);
        bool an, pn, rn, vn;
        Datum all = GetAttributeByNum(mh, 1, &an), pr = GetAttributeByNum(mh, 2, &pn), rs = GetAttributeByNum(mh, 3, &rn);

        (void) GetAttributeByNum(mh, 4, &vn);
        if (!(an && pn && rn && vn))            /* a row of NULLs IS NULL in SQL: no mask */
        {
            S->mask = true;
            S->mask_all = !an && DatumGetBool(all);
            S->mask_privs = pn ? NULL : enumset(pr, &F->e_priv);
            S->mask_res_null = rn;
            if (!rn)
            {
                ArrayType *a = DatumGetArrayTypeP(rs);
                ArrayIterator it = array_create_iterator(a, 0, NULL);
                Datum d;
                bool dn, found;

                /* walked element by element (a polling loop: a cancel is seen at once, even on millions of resources) */
                S->mask_set = uset_create(F->cx, 64, NULL);
                each_while (array_iterate(it, &d, &dn))
                    if (!dn)
                        (void) uset_insert(S->mask_set, *DatumGetUUIDP(d), &found);
                array_free_iterator(it);
            }
        }
    }
}

/* the refusals, in the reference's order: q8, unknown target, q18, then the actor; the validation refusals are raised by the answer loop */
static void
admit(Frame *F, GNode **t, int nt, GNode *actor, bool strict)
{
    if (F->q8)
        ereport(ERROR, (errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
                        errmsg("a path-step condition tests an answer or step conditions read edges in a cycle")));
    each_for (int i = 0, (i < nt), (i++))
        (void) node_ok(F, t[i]);
    if (actor)
        (void) node_ok(F, actor);
    fetch_all(F);
    each_for (int i = 0, (strict && i < nt), (i++))
        if (t[i]->st != NS_OK)
            ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE), errmsg("unknown target")));
    if (F->q18)
        ereport(ERROR, (errcode(ERRCODE_FEATURE_NOT_SUPPORTED), errmsg("nested criterion requirement")));
    if (actor && (actor->st != NS_OK || !F->subj[1].live))
        ereport(ERROR, (errcode(ERRCODE_INSUFFICIENT_PRIVILEGE), errmsg("actor is not in a principal state")));
}

/* ------------------------------------------------------------------------------------------------ census */

typedef struct StatRow { char name[NAMEDATALEN]; int64 scans, rows; } StatRow;
static StatRow last_stats[2 * N_IN + 64];
static int last_nstats;
static double last_ms;

static void
stat_row(const char *name, int64 scans, int64 rows)
{
    if (last_nstats < (int) lengthof(last_stats))
    {
        strlcpy(last_stats[last_nstats].name, name, NAMEDATALEN);
        last_stats[last_nstats].scans = scans;
        last_stats[last_nstats++].rows = rows;
    }
}

static void
census_save(Frame *F)
{
    instr_time now;

    INSTR_TIME_SET_CURRENT(now);
    INSTR_TIME_SUBTRACT(now, F->t0);
    last_ms = INSTR_TIME_GET_MILLISEC(now);
    last_nstats = 0;
    each_for (int i = 0, (i < N_IN + F->e_type.n), (i++))
    {
        Input *in = i < N_IN ? &F->in[i] : &F->types[i - N_IN].spec;

        if (in->scans)
            stat_row(in->name, in->scans, in->rows);
    }
    stat_row("@nodes_fetched", 0, F->n_fetched);
    stat_row("@node_revisits", 0, F->n_revisit);
    stat_row("@passes", 0, F->n_pass);
    stat_row("@evaluator_calls", 0, 1);
    stat_row("@us_compile", 0, (int64) F->us_build);
    stat_row("@program_bytes_built", 0, (int64) F->built_bytes);
    stat_row("@program_bytes_now", 0, (int64) MemoryContextMemAllocated(F->pcx, true));
    stat_row("@candidates", 0, F->n_cand);
    stat_row("@candidates_refused", 0, F->n_refused);
}

/* the end of every entry: the census, the relations closed, back to the caller's context */
static void
frame_end(Frame *F, MemoryContext old)
{
    census_save(F);
    frame_close(F);
    MemoryContextSwitchTo(old);
}

PG_FUNCTION_INFO_V1(authz_native_stats);
Datum
authz_native_stats(PG_FUNCTION_ARGS)
{
    ReturnSetInfo *rsi = (ReturnSetInfo *) fcinfo->resultinfo;

    InitMaterializedSRF(fcinfo, 0);
    each_for (int i = 0, (i < last_nstats), (i++))
    {
        Datum v[4] = {CStringGetTextDatum(last_stats[i].name), Int64GetDatum(last_stats[i].scans),
                      Int64GetDatum(last_stats[i].rows), Float8GetDatum(last_ms)};
        bool n[4] = {false, false, false, false};

        tuplestore_putvalues(rsi->setResult, rsi->setDesc, v, n);
    }
    return (Datum) 0;
}

/* ------------------------------------------------------------------------------------------------ producers */

/* Serialize the exact successful grants. The path is stored backwards, from the destination to its origin. */
static Datum
proof_array(Frame *F, List *proofs, Oid privilege, TupleDesc desc, Oid type)
{
    int count = list_length(proofs), i = 0;
    int16 length;
    bool byval;
    char align;
    Datum *rows = palloc(sizeof(Datum) * Max(1, count));

    ListCell *cell;

    each(cell, proofs)
    {
        const Proof *p = lfirst(cell);
        const Proof *path = p;
        Datum *nodes = palloc(p->depth * sizeof(Datum));
        Datum v[7];
        bool nulls[7] = {false, false, false, false, false, false, p->implication == NULL};

        each_for (int j = p->depth - 1, (j >= 0), (j--))
        {
            nodes[j] = UUIDPGetDatum(&path->node->id);
            path = path->source;
        }
        v[0] = Int64GetDatum(p->grant->id);
        v[1] = Int64GetDatum(p->grant->c->id);
        v[2] = nodes[0];
        v[3] = ObjectIdGetDatum(privilege);
        v[4] = PointerGetDatum(construct_array(nodes, p->depth, UUIDOID, UUID_LEN, false, TYPALIGN_CHAR));
        v[5] = ObjectIdGetDatum(F->e_priv.oid[p->grant->priv]);
        v[6] = p->implication ? Int64GetDatum(p->implication->id) : 0;
        rows[i++] = HeapTupleGetDatum(heap_form_tuple(desc, v, nulls));
    }
    get_typlenbyvalalign(type, &length, &byval, &align);
    return PointerGetDatum(construct_array(rows, count, type, length, byval, align));
}

static inline __attribute__((always_inline)) void
emit_decisions(Frame *F, ReturnSetInfo *rsi, Q *q, int nq, const Proofs *proof,
               TupleDesc proof_desc, Oid proof_type, bool collect)
{
    bool nulls[4] = {false, false, false, true};
    MemoryContext scratch = NULL;

    if (collect)
        scratch = AllocSetContextCreate(CurrentMemoryContext, "authorization proof row", ALLOCSET_SMALL_SIZES);

    each_for (int i = 0, (i < nq), (i++))
    {
        bool allowed = q[i].st == ST_T;
        Datum v[4] = {UUIDPGetDatum(&q[i].n->id), ObjectIdGetDatum(q[i].poid), BoolGetDatum(allowed), 0};

        if (collect)
        {
            nulls[3] = !allowed;
            if (allowed)
            {
                MemoryContext previous = MemoryContextSwitchTo(scratch);

                v[3] = proof_array(F, proof->answers[i], q[i].poid, proof_desc, proof_type);
                MemoryContextSwitchTo(previous);
            }
        }
        tuplestore_putvalues(rsi->setResult, rsi->setDesc, v, nulls);
        if (collect && allowed)
            MemoryContextReset(scratch);
    }
    if (collect)
        MemoryContextDelete(scratch);
}

typedef struct Demand { pg_uuid_t id; int p; Oid poid; } Demand;

static int
demand_cmp(const void *a, const void *b)
{
    const Demand *x = a, *y = b;
    int c = memcmp(x->id.data, y->id.data, UUID_LEN);

    AZ_POLL();
    return c ? c : x->p - y->p;
}

/* single question and many nodes: (subject, demands[], p_proofs) */
PG_FUNCTION_INFO_V1(authz_native_check);
Datum
authz_native_check(PG_FUNCTION_ARGS)
{
    MemoryContext work, old;
    Frame *F;
    ReturnSetInfo *rsi;
    Datum *el;
    bool *nulls;
    int nd, nq = 0, nk = 0, *qi;
    Demand *d;
    Q *q, *qk;
    GNode **t;
    NodeList tg = {0};
    Proofs proof;
    TupleDesc proof_desc = NULL;
    Oid proof_type = InvalidOid;
    bool explain;

    /* the argument-only refusals first, before the program is built */
    if (PG_ARGISNULL(0) || PG_ARGISNULL(1))
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE),
                        errmsg("authorization subject and demands are required")));
    if (PG_ARGISNULL(2))
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE), errmsg("authorization proof mode is required")));
    explain = PG_GETARG_BOOL(2);
    work = graph_work_context();
    old = MemoryContextSwitchTo(work);
    F = frame_begin(work);                  /* the catalog guard (42804), before any composite is decoded */
    rsi = graph_check_result(fcinfo);

    subject_load(F, PG_GETARG_DATUM(0));
    array_of(PG_GETARG_DATUM(1), &el, &nulls, &nd);
    d = palloc_array(Demand, Max(nd, 1));
    each_for (int i = 0, (i < nd), (i++))
    {
        HeapTupleHeader h;
        bool tn, pn;
        Datum tgt, pr;

        if (nulls[i])
            ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE), errmsg("authorization demand is NULL")));
        h = DatumGetHeapTupleHeader(el[i]);
        tgt = GetAttributeByNum(h, 1, &tn);
        pr = GetAttributeByNum(h, 2, &pn);
        if (tn || pn)
            ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE), errmsg("authorization demand is incomplete")));
        d[i] = (Demand) {*DatumGetUUIDP(tgt), enum_idx(&F->e_priv, DatumGetObjectId(pr)), DatumGetObjectId(pr)};
    }
    AZ_POLL();
    qsort(d, nd, sizeof(Demand), demand_cmp);
    each_for (int i = 0, (i < nd), (i++))
        if (i == 0 || demand_cmp(d + i - 1, d + i) != 0)
            d[nq++] = d[i];
    if (explain)
    {
        proof = (Proofs) {0};
        F->proof = &proof;
        proof.down = kv_create(F->cx, 64, NULL);
        proof.answers = palloc0(Max(nq, 1) * sizeof(List *));
        proof.base = palloc0(F->e_priv.n * sizeof(BaseProof));
        proof_type = get_element_type(TupleDescAttr(rsi->setDesc, 3)->atttypid);
        proof_desc = lookup_rowtype_tupdesc(proof_type, -1);
    }
    q = palloc0(Max(nq, 1) * sizeof(Q));
    qk = palloc0(Max(nq, 1) * sizeof(Q));
    qi = palloc(Max(nq, 1) * sizeof(int));
    t = palloc(Max(nq, 1) * sizeof(GNode *));
    each_for (int i = 0, (i < nq), (i++))
    {
        t[i] = node_get(F, &d[i].id);
        q[i] = (Q) {1, t[i], d[i].p, d[i].poid, ST_NONE};
        nl_push(&tg, t[i]);
    }
    nl_uniq(F, &tg);
    F->by_anchor = tg.n >= BY_ANCHOR_NODES;     /* a cross-tree path walked back pays only with many open nodes */
    F->n_targets = tg.n;
    admit(F, t, nq, F->subj[1].actor, false);
    /* a demand whose target is not an entity answers allowed=false (the product's check); the others are evaluated */
    each_for (int i = 0, (i < nq), (i++))
        if (t[i]->st != NS_OK)
            q[i].st = ST_F;
        else
            qk[nk++] = q[i], qi[nk - 1] = i;
    if (explain)
        run_checks(F, qk, nk, true);
    else
        run(F, qk, nk);
    each_for (int i = 0, (i < nk), (i++))
        q[qi[i]].st = qk[i].st;
    if (explain)
        each_for (int i = nk - 1, (i >= 0), (i--))
            proof.answers[qi[i]] = proof.answers[i];
    frame_end(F, old);
    if (explain)
    {
        emit_decisions(F, rsi, q, nq, &proof, proof_desc, proof_type, true);
        ReleaseTupleDesc(proof_desc);
    }
    else
        emit_decisions(F, rsi, q, nq, NULL, NULL, InvalidOid, false);
    MemoryContextDelete(work);
    return (Datum) 0;
}

/* ---- the subtree slice: the visited nodes in UUID preorder within the visit budget. Each round takes the first
 * SLICE_FRONT unexpanded nodes of the prefix and reads their children with one array scan per child type, stopped at the rows that can still enter the prefix. A
 * scan returns children by parent UUID: a parent past the stop expands in a later round, the one at the stop when its
 * read children already fill its room (the first parent always does, so every round progresses). */

typedef struct Slot { GNode *n; int depth; bool expanded; } Slot;

/* the children of the parents, one scan per type: complete per parent, or (cut[t]) stopped at a parent */
static void
slice_read(Frame *F, NodeList *par, int nt, int *types, int lim, int tag, GNode **cut, int *cutn)
{
    Input *in = inp(F, I_ENTITY);

    each_for (int t = 0, (t < nt), (t++))
    {
        KS ks[2] = {{E_TYPE, 0, 0}, {E_PARENT, SK_SEARCHARRAY, uuid_array(par)}};
        SysScanDesc s;
        HeapTuple row;
        GNode *last = NULL;
        int got = 0, lastn = 0;

        cut[t] = NULL;
        if (types[t] < 0)
            continue;
        ks[0].val = ObjectIdGetDatum(F->e_type.oid[types[t]]);
        s = scan_open(F, in, 1, 2, ks);
        each_while (((row = scan_next(in, s))))
        {
            GNode *x = fld_node(F, in, row, E_PARENT), *y = fld_node(F, in, row, E_ID);
            Ent *e = kget(F->kd, D_ASK, x->no, tag, 0);

            entity_row(F, in, row, y);
            if (!e->p)
                e->p = palloc0(sizeof(NodeList));
            if (!y->root)
                nl_push(e->p, y);
            lastn = x == last ? lastn + 1 : 1;
            last = x;
            if (++got == lim)
            {
                cut[t] = last, cutn[t] = lastn;     /* stopped: parents after `last` are unread */
                break;
            }
        }
        systable_endscan(s);
    }
}

/* the anonymous actor: the one entity of the type that carries the public annotation */
static GNode *
anonymous_actor(Frame *F)
{
    each_for (int ty = 0, (ty < F->e_type.n), (ty++))
        if (F->types[ty].pub >= 0)
        {
            Input *in = inp(F, I_ENTITY);
            KS k = {E_TYPE, 0, ObjectIdGetDatum(F->e_type.oid[ty])};
            SysScanDesc s = scan_open(F, in, 1, 1, &k);
            HeapTuple t;
            GNode *a = NULL;
            int n = 0;

            each_while ((n < 2 && (t = scan_next(in, s))))
                entity_row(F, in, t, a = fld_node(F, in, t, E_ID)), n++;
            systable_endscan(s);
            if (n != 1)
                ereport(ERROR, (errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
                                errmsg("the public annotation needs exactly one actor of its type")));
            return a;
        }
    ereport(ERROR, (errcode(ERRCODE_FEATURE_NOT_SUPPORTED), errmsg("no type carries the public annotation")));
    return NULL;
}

static Datum
allowed_array(Frame *F, Q *q, int npv)
{
    Datum *v = palloc(Max(npv, 1) * sizeof(Datum));
    int n = 0;

    each_for (int j = 0, (j < npv), (j++))
        if (q[j].st == ST_T)
            v[n++] = ObjectIdGetDatum(q[j].poid);
    return PointerGetDatum(construct_array(v, n, F->e_priv.typid, sizeof(Oid), true, TYPALIGN_INT));
}

/* (subject, root, privileges[], child types[], visit budget, with anonymous): the visited nodes with the subject's
 * allowed privileges and, when asked, the anonymous actor's on the nodes the first privilege allows */
PG_FUNCTION_INFO_V1(graph_subtree);
Datum
graph_subtree(PG_FUNCTION_ARGS)
{
    ReturnSetInfo *rsi = (ReturnSetInfo *) fcinfo->resultinfo;
    MemoryContext work, old;
    Frame *F;
    Datum *el, *tel, *own, *anon = NULL;
    bool *nulls, *tnulls, with_anon;
    int nt, *types, max, npv, ne = 0, np = 0, *fr, *cutn, *depth;
    Oid *poids;
    GNode *root, **out, **cut;
    Slot *page, *next;
    Q *q, *aq = NULL;

    if (PG_ARGISNULL(0) || PG_ARGISNULL(1) || PG_ARGISNULL(2) || PG_ARGISNULL(3) || PG_ARGISNULL(4))
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE), errmsg("subtree arguments are required")));
    /* the child types are a set (ADDENDUM-3): reduced to distinct values once, at the entry, before any read */
    array_of(PG_GETARG_DATUM(3), &tel, &tnulls, &nt);
    {
        int k = 0;

        each_for (int i = 0, (i < nt), (i++))
        {
            bool dup = false;

            each_for (int j = 0, (j < k), (j++))
                dup = dup || (tnulls[j] == tnulls[i] && (tnulls[i] || tel[j] == tel[i]));
            if (!dup)
                tel[k] = tel[i], tnulls[k++] = tnulls[i];
        }
        nt = k;
    }
    InitMaterializedSRF(fcinfo, 0);
    work = graph_work_context();
    old = MemoryContextSwitchTo(work);
    F = frame_begin(work);
    subject_load(F, PG_GETARG_DATUM(0));
    root = node_get(F, PG_GETARG_UUID_P(1));
    array_of(PG_GETARG_DATUM(2), &el, &nulls, &npv);
    if (npv < 1)
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE), errmsg("subtree needs a privilege")));
    poids = palloc(npv * sizeof(Oid));
    each_for (int i = 0, (i < npv), (i++))
        poids[i] = DatumGetObjectId(el[i]);
    types = palloc(Max(nt, 1) * sizeof(int));
    each_for (int i = 0, (i < nt), (i++))
        types[i] = tnulls[i] ? -1 : enum_idx(&F->e_type, DatumGetObjectId(tel[i]));
    max = Max(PG_GETARG_INT32(4), 0);
    with_anon = !PG_ARGISNULL(5) && PG_GETARG_BOOL(5);
    F->by_anchor = true;            /* a slice: many open nodes */
    F->n_targets = max;
    admit(F, &root, 1, F->subj[1].actor, true);
    clos_add(F, root);
    page = palloc((max + 2) * sizeof(Slot));
    next = palloc((max + 2) * sizeof(Slot));
    fr = palloc(SLICE_FRONT * sizeof(int));
    cut = palloc(Max(nt, 1) * sizeof(GNode *));
    cutn = palloc(Max(nt, 1) * sizeof(int));
    q = palloc(Max(max, 1) * Max(npv, 1) * sizeof(Q));
    page[np++] = (Slot) {root, 0, false};     /* the root opens the prefix; it is not visited */
    each_for (int round = 1, (true), (round++))
    {
        NodeList par = {0};
        int nf = 0, first = -1, nn = 0;

        each_for (int i = 0, (i < np && nf < SLICE_FRONT), (i++))
            if (!page[i].expanded)
                fr[nf++] = i;
        if (nf == 0)
            break;
        each_for (int i = 0, (i < nf), (i++))
            nl_push(&par, page[fr[i]].n);
        first = fr[0];
        if (max - first <= 0)
        {
            each_for (int i = 0, (i < nf), (i++))
                page[fr[i]].expanded = true;    /* no room left in the prefix: nothing is read */
            continue;
        }
        slice_read(F, &par, nt, types, max - first, round, cut, cutn);
        F->stamp++;
        each_for (int j = 0, (j < par.n), (j++))
            par.v[j]->mark = F->stamp;      /* this round's parents */
        /* the prefix again: each expanded parent followed by its children, cut at the budget */
        each_for (int i = 0, (i < np && nn <= max), (i++))
        {
            Ent *e = kv_lookup(F->kd, ((Key) {page[i].n->no, D_ASK, round, 0}));
            bool done = !page[i].expanded && page[i].n->mark == F->stamp;
            NodeList *kids = e ? e->p : NULL;

            next[nn++] = page[i];
            each_for (int t = 0, (done && t < nt), (t++))
                if (cut[t])
                {
                    int c = memcmp(page[i].n->id.data, cut[t]->id.data, UUID_LEN);

                    done = c < 0 || (c == 0 && cutn[t] >= max - (nn - 1));
                }
            if (!done || page[i].expanded)
                continue;
            next[nn - 1].expanded = true;
            if (kids && kids->n > 1 && nt > 1)
            {
                AZ_POLL();
                qsort(kids->v, kids->n, sizeof(GNode *), u_cmp);
            }
            each_for (int j = 0, (kids && j < kids->n && nn <= max), (j++))
                next[nn++] = (Slot) {kids->v[j], page[i].depth + 1, false};
        }
        memcpy(page, next, nn * sizeof(Slot));
        np = nn;
    }
    ne = np - 1;
    out = palloc(Max(ne, 1) * sizeof(GNode *));
    depth = palloc(Max(ne, 1) * sizeof(int));
    each_for (int i = 1, (i < np), (i++))
        out[i - 1] = page[i].n, depth[i - 1] = page[i].depth;
    /* every kept node and privilege, once */
    each_for (int i = 0, (i < ne), (i++))
        each_for (int j = 0, (j < npv), (j++))
            q[i * npv + j] = (Q) {1, out[i], enum_idx(&F->e_priv, poids[j]), poids[j], ST_NONE};
    run(F, q, ne * npv);
    own = palloc(Max(ne, 1) * sizeof(Datum));
    each_for (int i = 0, (i < ne), (i++))
        own[i] = allowed_array(F, &q[i * npv], npv);
    if (with_anon)
    {
        /* the anonymous actor over the same frame, unmasked, on the visible nodes; a closure of its own */
        GNode *a = anonymous_actor(F);
        int s, nv = 0, ak = 0;

        phase_new(F);
        s = subj_new(F, a);
        each_while ((node_spec(F, a) == TV_P))
            fetch_all(F);
        F->subj[s].live = a->live;
        F->subj[s].aud = class_aud(F, a->type, a->kind);
        aq = palloc(Max(ne * npv, 1) * sizeof(Q));
        each_for (int i = 0, (i < ne), (i++))
            each_for (int j = 0, (q[i * npv].st == ST_T && j < npv), (j++))
                aq[nv++] = (Q) {s, out[i], q[i * npv + j].p, poids[j], a->live ? ST_NONE : ST_F};
        run(F, aq, nv);
        anon = palloc(Max(ne, 1) * sizeof(Datum));

        each_for (int i = 0, (i < ne), (i++))
            anon[i] = q[i * npv].st == ST_T ? allowed_array(F, &aq[(ak++) * npv], npv) : (Datum) 0;
    }
    frame_end(F, old);
    each_for (int i = 0, (i < ne), (i++))
    {
        bool n[6] = {false, false, false, false, false, !with_anon || q[i * npv].st != ST_T};
        Datum v[6] = {UUIDPGetDatum(&out[i]->id), UUIDPGetDatum(&out[i]->parent_id), Int32GetDatum(depth[i]),
                      BoolGetDatum(q[i * npv].st == ST_T), own[i], n[5] ? (Datum) 0 : anon[i]};

        tuplestore_putvalues(rsi->setResult, rsi->setDesc, v, n);
    }
    MemoryContextDelete(work);
    return (Datum) 0;
}

/* ---- stage 2: authz_subtree_batch, the product walker's contract. The subject is the caller's bound acting identity. The walk is structural (descent ignores
 * verdicts), so it is computed as a UUID-preorder prefix of at most 7 x batch visits (one more to know whether it ended),
 * then evaluated in one answer run; row 0 carries the status, rows 1.. the faces. */

#define SB_ALL (-2)                 /* a level that reads every child type (one scan by parent) */
#define ERRCODE_AUTHZ_NO_IDENTITY MAKE_SQLSTATE('A', 'K', 'Z', '0', '1')

/* the subject the product binds: authz_subject_of(requester, effective) of authz_bound_identity() (AKZ01 without one) */
static Datum
bound_subject(void)
{
    Datum d = (Datum) 0;
    bool isnull = true;
    Oid argt[2] = {UUIDOID, UUIDOID};

    if (!OidIsValid(LookupFuncName(list_make2(makeString("public"), makeString("authz_bound_identity")), 0, NULL, true))
        || !OidIsValid(LookupFuncName(list_make2(makeString("public"), makeString("authz_subject_of")), 2, argt, true)))
        ereport(ERROR, (errcode(ERRCODE_AUTHZ_NO_IDENTITY), errmsg("authorization needs a bound acting identity")));
    SPI_connect();
    if (SPI_execute("SELECT public.authz_subject_of(b.requester, b.effective) FROM public.authz_bound_identity() b", true, 2)
        == SPI_OK_SELECT && SPI_processed == 1)
        d = SPI_getbinval(SPI_tuptable->vals[0], SPI_tuptable->tupdesc, 1, &isnull);
    if (isnull)
        ereport(ERROR, (errcode(ERRCODE_AUTHZ_NO_IDENTITY), errmsg("authorization needs a bound acting identity")));
    d = SPI_datumTransfer(d, false, -1);
    SPI_finish();
    return d;
}

/* an array argument as a set of enum OIDs (ADDENDUM-3): NULL elements dropped, repeats removed, once, before any read */
static int
oid_set(Datum a, Oid **out)
{
    Datum *el;
    bool *nl;
    int n, k = 0;

    array_of(a, &el, &nl, &n);
    *out = palloc(Max(n, 1) * sizeof(Oid));
    each_for (int i = 0, (i < n), (i++))
    {
        bool dup = nl[i];

        each_for (int j = 0, (!dup && j < k), (j++))
            dup = (*out)[j] == DatumGetObjectId(el[i]);
        if (!dup)
            (*out)[k++] = DatumGetObjectId(el[i]);
    }
    return k;
}

static Bitmapset *
type_set(Frame *F, Oid *o, int n)
{
    Bitmapset *b = NULL;

    each_for (int i = 0, (i < n), (i++))
        if (enum_idx(&F->e_type, o[i]) >= 0)
            b = bms_add_member(b, enum_idx(&F->e_type, o[i]));
    return b;
}

typedef struct Walk
{
    int maxd;
    bool all, welcome;              /* all: p_types NULL */
    Bitmapset *faces, *stop, **readable;    /* readable[k]: the child types read with k levels left below them */
    int **rt, *nrt;                 /* readable[k] as a scan list (SB_ALL for every type) */
    int kcap;                       /* reach is a fixed point beyond the type count: k is capped there (max_depth may be
                                     * INT_MAX, as the product passes) */
} Walk;

/* readable at depth d: every type (p_types NULL); the face types (welcome_only); else the face types and the types that
 * reach one through entity_type_allowed_hierarchy within the depth left (maxd - d levels) */
static void
walk_levels(Frame *F, Walk *W)
{
    Bitmapset *reach = NULL;        /* the types reaching a face type within k levels, k growing */

    W->kcap = Min(W->maxd, F->e_type.n + 1);
    W->readable = palloc0((W->kcap + 1) * sizeof(Bitmapset *));
    W->rt = palloc0((W->kcap + 1) * sizeof(int *));
    W->nrt = palloc0((W->kcap + 1) * sizeof(int));
    each_for (int k = 0, (k <= W->kcap), (k++))
    {
        int t = -1;

        W->readable[k] = W->welcome ? bms_copy(W->faces) : W->all ? NULL
            : bms_union(W->faces, bms_difference(reach, W->stop));  /* a stop type is never descended: no corridor */
        W->rt[k] = palloc(Max(F->e_type.n, 1) * sizeof(int));
        if (W->all && !W->welcome)
            W->rt[k][W->nrt[k]++] = SB_ALL;
        else
            each_while (((t = bms_next_member(W->readable[k], t)) >= 0))
                W->rt[k][W->nrt[k]++] = t;
        {
            Bitmapset *next = reach, *goal = bms_union(W->faces, W->welcome ? reach : bms_difference(reach, W->stop));

            each_for (int u = 0, (!W->all && u < F->e_type.n), (u++))
                if (bms_overlap(F->hkids[u], goal))
                    next = bms_add_member(next, u);
            reach = next;
        }
    }
}

/* the level index of depth d (1..maxd): its levels left below, capped at the fixed point */
static inline int
walk_k(Walk *W, int d)
{
    int k = W->maxd - d;

    return k > W->kcap ? W->kcap : k;
}

/* the children of n at depth d are read: within maxd, not a stop type below the root (welcome_only ignores stop_at),
 * and some type readable there */
static bool
walk_descends(Walk *W, GNode *n, int d, bool root)
{
    return d < W->maxd && (root || W->welcome || !bms_is_member(n->type, W->stop))
        && ((W->all && !W->welcome) || !bms_is_empty(W->readable[walk_k(W, d + 1)]));   /* welcome_only, types NULL: none */
}

typedef struct WSlot { GNode *n; int depth; bool expanded, skip; } WSlot;

/* the children of the parents (all of one depth d), one scan per readable type (or one by parent), stopped at `lim`
 * rows; above `after_id` only (a right-sibling read) when given */
static void
walk_read(Frame *F, Walk *W, NodeList *par, int d, int lim, int tag, GNode **cut, int *cutn, const pg_uuid_t *after_id)
{
    Input *in = inp(F, I_ENTITY);

    each_for (int t = 0, (t < W->nrt[walk_k(W, d)]), (t++))
    {
        KS ks[3];
        int nk = 0, ix;
        SysScanDesc s;
        HeapTuple row;
        GNode *last = NULL;
        int got = 0, lastn = 0;

        cut[t] = NULL;
        if (W->rt[walk_k(W, d)][t] == SB_ALL)
            ix = 2;
        else
            ix = 1, ks[nk++] = (KS) {E_TYPE, 0, ObjectIdGetDatum(F->e_type.oid[W->rt[walk_k(W, d)][t]])};
        ks[nk++] = (KS) {E_PARENT, after_id ? 0 : SK_SEARCHARRAY, after_id ? UUIDPGetDatum(&par->v[0]->id) : uuid_array(par)};
        if (after_id)
            ks[nk++] = (KS) {E_ID, KS_GT, UUIDPGetDatum(after_id)};
        s = scan_open(F, in, ix, nk, ks);
        each_while (((row = scan_next(in, s))))
        {
            GNode *x = fld_node(F, in, row, E_PARENT), *y = fld_node(F, in, row, E_ID);
            Ent *e = kget(F->kd, D_ASK, x->no, tag, 0);

            entity_row(F, in, row, y);
            if (!e->p)
                e->p = palloc0(sizeof(NodeList));
            if (!y->root)
                nl_push(e->p, y);
            lastn = x == last ? lastn + 1 : 1;
            last = x;
            if (++got == lim)
            {
                cut[t] = last, cutn[t] = lastn;
                break;
            }
        }
        systable_endscan(s);
    }
}

/* the kids of x read by `tag`, in UUID order (several typed scans are merged) */
static NodeList *
walk_kids(Frame *F, Walk *W, GNode *x, int tag, int d)
{
    Ent *e = kv_lookup(F->kd, ((Key) {x->no, D_ASK, tag, 0}));
    NodeList *k = e ? e->p : NULL;

    if (k && k->n > 1 && W->nrt[walk_k(W, d)] > 1)
    {
        AZ_POLL();
        qsort(k->v, k->n, sizeof(GNode *), u_cmp);
    }
    return k;
}

/* expand the page (a preorder prefix of slots) until no slot is open or `max` slots are kept */
static int
walk_expand(Frame *F, Walk *W, WSlot *page, WSlot *next, int np, int max, int *round)
{
    int *fr = palloc(SLICE_FRONT * sizeof(int));
    GNode **cut = palloc(Max(F->e_type.n, 1) * sizeof(GNode *));
    int *cutn = palloc(Max(F->e_type.n, 1) * sizeof(int));

    each_while (true)
    {
        NodeList par = {0};
        int nf = 0, first = -1, nn = 0, d = -1, tag = ++(*round);

        each_for (int i = 0, (i < np && nf < SLICE_FRONT), (i++))
            if (!page[i].expanded && (d < 0 || page[i].depth == d))
                fr[nf++] = i, d = page[i].depth;
        if (nf == 0)
            break;
        each_for (int i = 0, (i < nf), (i++))
            nl_push(&par, page[fr[i]].n);
        first = fr[0];
        if (max - first <= 0)
        {
            each_for (int i = 0, (i < nf), (i++))
                page[fr[i]].expanded = true;
            continue;
        }
        walk_read(F, W, &par, d + 1, max - first, tag, cut, cutn, NULL);
        F->stamp++;
        each_for (int j = 0, (j < par.n), (j++))
            par.v[j]->mark = F->stamp;
        each_for (int i = 0, (i < np && nn <= max), (i++))
        {
            bool done = !page[i].expanded && page[i].n->mark == F->stamp;
            NodeList *kids;

            next[nn++] = page[i];
            each_for (int t = 0, (done && t < W->nrt[walk_k(W, d + 1)]), (t++))
                if (cut[t])
                {
                    int c = memcmp(page[i].n->id.data, cut[t]->id.data, UUID_LEN);

                    done = c < 0 || (c == 0 && cutn[t] >= max - (nn - 1));
                }
            if (!done || page[i].expanded)
                continue;
            next[nn - 1].expanded = true;
            kids = walk_kids(F, W, page[i].n, tag, d + 1);
            each_for (int j = 0, (kids && j < kids->n && nn <= max), (j++))
                next[nn++] = (WSlot) {kids->v[j], d + 1, !walk_descends(W, kids->v[j], d + 1, false), false};
        }
        memcpy(page, next, nn * sizeof(WSlot));
        np = nn;
    }
    return np;
}

/* the answers of node x for the requested privileges: qbase[x->no] is the first of its npp questions (-1: not asked) */
static bool
held_j(Q *q, int *qbase, GNode *x, int j)
{
    return x && qbase[x->no] >= 0 && q[qbase[x->no] + j].st == ST_T;
}

static bool
held_any(Q *q, int *qbase, int npp, GNode *x)
{
    bool h = false;

    each_for (int j = 0, (!h && j < npp), (j++))
        h = held_j(q, qbase, x, j);
    return h;
}

/* ask the npp privileges of n nodes (appended at q[*nq]), the kinds the filter tests read first; every answer indexed */
static int *
subtree_ask(Frame *F, Q *q, int *nq, GNode **nodes, int n, Oid *pp, int npp, bool kf)
{
    int n0 = *nq, *qbase;
    bool pend = kf;

    each_for (int i = 0, (i < n), (i++))
        each_for (int j = 0, (j < npp), (j++))
            q[(*nq)++] = (Q) {1, nodes[i], enum_idx(&F->e_priv, pp[j]), pp[j], ST_NONE};
    each_while (pend)
    {
        pend = false;
        each_for (int i = 0, (i < n), (i++))
            pend = node_spec(F, nodes[i]) == TV_P || pend;
        fetch_all(F);
    }
    run(F, q + n0, *nq - n0);
    qbase = palloc((F->nnodes + 1) * sizeof(int));
    memset(qbase, -1, (F->nnodes + 1) * sizeof(int));
    each_for (int i = 0, (i < *nq), (i += npp))
        qbase[q[i].n->no] = i;
    return qbase;
}

/* row 0, the status: rank 0, the root, its held subset of the privileges, cursor_valid, visited, resume_after, ended */
static void
subtree_row0(ReturnSetInfo *rsi, Frame *F, GNode *root, Oid *pp, int npp, Q *q, int *qbase, bool valid, int visited,
             GNode *resume_after, bool ended)
{
    Datum v[10], *pv = palloc(Max(npp, 1) * sizeof(Datum));
    bool n[10] = {false, false, true, true, false, false, false, !resume_after, false, true};
    int k = 0;

    each_for (int j = 0, (qbase && j < npp), (j++))
        if (held_j(q, qbase, root, j))
            pv[k++] = ObjectIdGetDatum(pp[j]);
    v[0] = Int64GetDatum(0);
    v[1] = UUIDPGetDatum(&root->id);
    v[2] = v[3] = v[9] = (Datum) 0;
    v[4] = PointerGetDatum(construct_array(pv, k, F->e_priv.typid, sizeof(Oid), true, TYPALIGN_INT));
    v[5] = BoolGetDatum(valid);
    v[6] = Int32GetDatum(visited);
    v[7] = resume_after ? UUIDPGetDatum(&resume_after->id) : (Datum) 0;
    v[8] = BoolGetDatum(ended);
    tuplestore_putvalues(rsi->setResult, rsi->setDesc, v, n);
}

/* row 0 only: a denied required root, a refused cursor or batch <= 0 (no descendant was asked) */
static Datum
subtree_status(ReturnSetInfo *rsi, Frame *F, MemoryContext old, MemoryContext work, GNode *root, Oid *pp, int npp, Q *q,
               int *qbase, bool valid, int visited, GNode *resume_after, bool ended)
{
    frame_end(F, old);
    subtree_row0(rsi, F, root, pp, npp, q, qbase, valid, visited, resume_after, ended);
    MemoryContextDelete(work);
    return (Datum) 0;
}

PG_FUNCTION_INFO_V1(authz_subtree_batch);
Datum
authz_subtree_batch(PG_FUNCTION_ARGS)
{
    ReturnSetInfo *rsi;
    MemoryContext work, old;
    Frame *F;
    Datum subj;
    Oid *pt = NULL, *pp, *pstop = NULL, *pk = NULL, *pkt = NULL;
    int npt = 0, npp, nstop = 0, nk = 0, nkt = 0, batch, budget, max, np = 0, round = 0, nseq = 0, nq = 0, faces = 0,
        lastface = -1, visited, *qbase = NULL, npath = 0;
    bool require_root, include_root, resume, welcome, with_anon, rootface, cursor_valid = true, ended, kf, ktf, root_asked;
    Bitmapset *kinds = NULL, *kind_types = NULL;
    GNode *root, *after = NULL, **seq, *rootpar = NULL, **path = NULL, *resume_node = NULL;
    WSlot *page, *next;
    Walk W = {0};
    Q *q;
    bool *isface;
    Datum *anon = NULL, anon_root = (Datum) 0;

    /* (1) the caller's bound acting identity, before any argument */
    subj = bound_subject();
    /* (2) the arguments: root, max_depth, privileges and batch are required */
    if (PG_ARGISNULL(0) || PG_ARGISNULL(2) || PG_ARGISNULL(5) || PG_ARGISNULL(8))
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE),
                        errmsg("subtree batch: root, max_depth, privileges and batch are required")));
    require_root = !PG_ARGISNULL(1) && PG_GETARG_BOOL(1);
    include_root = !PG_ARGISNULL(3) && PG_GETARG_BOOL(3);
    resume = !PG_ARGISNULL(7) && PG_GETARG_BOOL(7);
    welcome = PG_NARGS() > 12 && !PG_ARGISNULL(12) && PG_GETARG_BOOL(12);
    with_anon = PG_NARGS() > 13 && !PG_ARGISNULL(13) && PG_GETARG_BOOL(13);
    W.maxd = Max(PG_GETARG_INT32(2), 0);
    batch = PG_GETARG_INT32(8);
    W.all = PG_ARGISNULL(4);
    if (!W.all)
        npt = oid_set(PG_GETARG_DATUM(4), &pt);
    npp = oid_set(PG_GETARG_DATUM(5), &pp);
    if (npp == 0)
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE), errmsg("subtree batch needs a privilege")));
    if (PG_NARGS() > 9 && !PG_ARGISNULL(9))
        nstop = oid_set(PG_GETARG_DATUM(9), &pstop);
    kf = PG_NARGS() > 10 && !PG_ARGISNULL(10);     /* a kind filter (an empty list admits no kind) */
    if (kf)
        nk = oid_set(PG_GETARG_DATUM(10), &pk);
    ktf = PG_NARGS() > 11 && !PG_ARGISNULL(11);    /* kind_types given: the kind filter applies to those types only */
    if (ktf)
        nkt = oid_set(PG_GETARG_DATUM(11), &pkt);
    budget = 7 * Max(batch, 0);     /* the visit budget: 7 x batch, named here only */
    rsi = (ReturnSetInfo *) fcinfo->resultinfo;
    InitMaterializedSRF(fcinfo, 0);
    work = graph_work_context();
    old = MemoryContextSwitchTo(work);
    F = frame_begin(work);
    subject_load(F, subj);
    root = node_get(F, PG_GETARG_UUID_P(0));
    if (!PG_ARGISNULL(6))
        after = node_get(F, PG_GETARG_UUID_P(6));
    W.welcome = welcome;
    W.faces = type_set(F, pt, npt);
    W.stop = type_set(F, pstop, nstop);
    kind_types = ktf ? type_set(F, pkt, nkt) : NULL;
    each_for (int i = 0, (i < nk), (i++))
    {
        int k = enum_idx(&F->e_kind, pk[i]);

        if (k >= 0)
            kinds = bms_add_member(kinds, F->kind_code[k]);
    }
    /* the privileges in enum order (each face's held subset is reported sorted) */
    {
        int *ix = palloc(npp * sizeof(int)), k = 0;

        each_for (int j = 0, (j < F->e_priv.n), (j++))
            each_for (int i = 0, (i < npp), (i++))
                if (enum_idx(&F->e_priv, pp[i]) == j)
                    ix[k++] = i;
        {
            Oid *s = palloc(npp * sizeof(Oid));

            each_for (int i = 0, (i < k), (i++))
                s[i] = pp[ix[i]];
            pp = s, npp = k;
        }
    }
    walk_levels(F, &W);
    F->by_anchor = true;
    F->n_targets = Max(budget, 1);
    admit(F, &root, 1, F->subj[1].actor, false);
    if (after)
    {
        each_while (node_ok(F, after) == TV_P)
            fetch_all(F);
    }
    /* the cursor's path to the root: after's ancestors (a1..ak = after), within max_depth */
    if (after && after != root)
    {
        GNode *x = after, *p;

        int cap = 16;

        path = palloc(cap * sizeof(GNode *));
        each_while ((cursor_valid && x != root))
        {
            tv v;

            each_while (((v = node_parent(F, x, &p)) == TV_P))
                fetch_all(F);
            if (v != TV_T || npath >= W.maxd || x->root)
                cursor_valid = false;
            else
            {
                if (npath == cap)
                    cap *= 2, path = repalloc(path, cap * sizeof(GNode *));
                path[npath++] = x, x = p;
            }
        }
        /* path[0] = after .. path[npath-1] = a1; stop types and the welcome rule on the way */
        each_for (int i = 0, (cursor_valid && i < npath), (i++))
        {
            bool inner = i > 0;

            if (welcome && !bms_is_member(path[i]->type, W.faces))
                cursor_valid = false;
            if (!welcome && inner && bms_is_member(path[i]->type, W.stop))
                cursor_valid = false;
        }
    }
    else if (after == root && !include_root)
        cursor_valid = false;       /* after = root needs include_root, also on resume */
    /* admission, in order, each asking only what it decides (a later question can never pre-empt an earlier answer):
     * a required root alone; then the cursor (structure, then its own face and privilege); then batch <= 0. A status
     * return shows the root's privileges only when the root was asked (require_root) */
    q = palloc((budget + npath + 4) * npp * sizeof(Q));
#define FACE_TYPE(x) ((x)->st == NS_OK && (x)->type >= 0 && (W.all || bms_is_member((x)->type, W.faces)) \
                      && (!kf || (ktf && !bms_is_member((x)->type, kind_types)) || ((x)->kind >= 0 && bms_is_member((x)->kind, kinds))))
    if (require_root)
    {
        qbase = subtree_ask(F, q, &nq, &root, root->st == NS_OK ? 1 : 0, pp, npp, kf);
        if (!held_any(q, qbase, npp, root))
            return subtree_status(rsi, F, old, work, root, pp, npp, q, NULL, false, 0, NULL, true);
    }
    if (cursor_valid && after && !resume)
    {
        qbase = subtree_ask(F, q, &nq, &after, after->st == NS_OK && !(after == root && require_root) ? 1 : 0, pp, npp, kf);
        if (!FACE_TYPE(after) || !held_any(q, qbase, npp, after))
            cursor_valid = false;
    }
    /* ROW0-CONTRACT steps 2 and 3: a refused cursor shows the root's privileges only when the root is required; batch <= 0
     * shows them when the root was required or was the passed cursor */
    if (!cursor_valid)
        return subtree_status(rsi, F, old, work, root, pp, npp, q, require_root ? qbase : NULL, false, 0, NULL, true);
    root_asked = require_root || (after == root && !resume && include_root);
    if (batch <= 0)
        return subtree_status(rsi, F, old, work, root, pp, npp, q, root_asked ? qbase : NULL, true, 0, NULL, false);
    each_while ((node_parent(F, root, &rootpar) == TV_P))
        fetch_all(F);
    if (root->st != NS_OK || root->root)
        rootpar = NULL;
    /* the visits are the nodes strictly below the root: at most budget, one more to know whether the walk ended. The
     * root face (include_root, no cursor) is a face but not a visit (the product ABI) */
    rootface = include_root && !after;
    max = budget + 1;
    page = palloc((max + 4) * sizeof(WSlot));
    next = palloc((max + 4) * sizeof(WSlot));
    page[np++] = (WSlot) {root, 0, true, true};
    {
        if (!after || after == root)
            page[0].expanded = !walk_descends(&W, root, 0, true);
        else
        {
            /* the preorder after `after`: its subtree (never below a stop-type after), then the right siblings of each
             * level up to the root, each read above the path node with that level's readable types */
            int tag;
            GNode **cut = palloc(Max(F->e_type.n, 1) * sizeof(GNode *));
            int *cutn = palloc(Max(F->e_type.n, 1) * sizeof(int));

            page[np++] = (WSlot) {after, npath, !walk_descends(&W, after, npath, false)
                                  || (!welcome && bms_is_member(after->type, W.stop)), true};   /* welcome_only ignores stop_at */
            each_for (int i = 0, (i < npath && np < max + 2), (i++))
            {
                NodeList one = {0}, *kids;
                GNode *parent = i + 1 < npath ? path[i + 1] : root;
                int d = npath - i;

                tag = ++round;
                nl_push(&one, parent);
                walk_read(F, &W, &one, d, max + 2 - np, tag, cut, cutn, &path[i]->id);
                kids = walk_kids(F, &W, parent, tag, d);
                each_for (int j = 0, (kids && j < kids->n && np < max + 2), (j++))
                    page[np++] = (WSlot) {kids->v[j], d, !walk_descends(&W, kids->v[j], d, false), false};
            }
        }
        np = walk_expand(F, &W, page, next, np, max + (after && after != root ? 2 : 1), &round);
    }
    /* the visit sequence (the root and a cursor's after are not visits), at most max */
    seq = palloc((max + 1) * sizeof(GNode *));
    each_for (int i = 0, (i < np && nseq < max), (i++))
        if (!page[i].skip)
            seq[nseq++] = page[i].n;
    /* ROW0-CONTRACT step 4, a page. The root (asked now if not yet), its parent and the cursor's path first (the face
     * rows' parent and depth); then the walker's steps: each reads a window of the next walk nodes and answers them */
    {
        GNode **all = palloc((npath + 2) * sizeof(GNode *));
        int na = 0;

        if (root->st == NS_OK && !root_asked)
            all[na++] = root;
        if (rootpar)
            all[na++] = rootpar;
        each_for (int i = 0, (i < npath), (i++))
            if (!(i == 0 && !resume))
                all[na++] = path[i];
        qbase = subtree_ask(F, q, &nq, all, na, pp, npp, kf);
    }
    rootface = rootface && FACE_TYPE(root) && held_any(q, qbase, npp, root);
    faces = rootface ? 1 : 0;
    isface = palloc0((nseq + 1) * sizeof(bool));
    visited = 0;
    resume_node = NULL;
    ended = W.maxd == 0;
    {
        int pos = 0, floor = 32;    /* the window floor doubles after each unfinished window (the mounted walker) */

        each_while ((!ended && faces < batch && visited < budget))
        {
            int window = Min(Max(batch - faces, floor), budget - visited), fetched = Min(window, nseq - pos), consumed;

            if (fetched <= 0)
            {
                ended = true;
                break;
            }
            qbase = subtree_ask(F, q, &nq, seq + pos, fetched, pp, npp, kf);
            each_for (int i = pos, (i < pos + fetched && faces < batch), (i++))
                if (FACE_TYPE(seq[i]) && held_any(q, qbase, npp, seq[i]))
                    isface[i] = true, faces++, lastface = i;
            consumed = faces >= batch ? lastface - pos + 1 : fetched;
            visited += consumed;
            resume_node = seq[pos + consumed - 1];
            ended = consumed == fetched && fetched < window;
            pos += consumed;
            floor = floor > INT_MAX / 2 ? INT_MAX : floor * 2;
        }
    }
    if (with_anon && faces > 0)
    {
        GNode *a = anonymous_actor(F);
        int s, nv = 0;
        Q *aq = palloc(Max((faces + 1) * npp, 1) * sizeof(Q));

        phase_new(F);
        s = subj_new(F, a);
        each_while ((node_spec(F, a) == TV_P))
            fetch_all(F);
        F->subj[s].live = a->live;
        F->subj[s].aud = class_aud(F, a->type, a->kind);
        each_for (int j = 0, (rootface && j < npp), (j++))
            aq[nv++] = (Q) {s, root, enum_idx(&F->e_priv, pp[j]), pp[j], a->live ? ST_NONE : ST_F};
        each_for (int i = 0, (i < nseq), (i++))
            each_for (int j = 0, (isface[i] && j < npp), (j++))
                aq[nv++] = (Q) {s, seq[i], enum_idx(&F->e_priv, pp[j]), pp[j], a->live ? ST_NONE : ST_F};
        run(F, aq, nv);
        anon = palloc0((nseq + 1) * sizeof(Datum));
        nv = 0;
        if (rootface)
            anon_root = allowed_array(F, &aq[(nv++) * npp], npp);
        each_for (int i = 0, (i < nseq), (i++))
            if (isface[i])
                anon[i] = allowed_array(F, &aq[(nv++) * npp], npp);
    }
    frame_end(F, old);
    subtree_row0(rsi, F, root, pp, npp, q, qbase, true, visited, resume_node, ended);
    /* rows 1..: the faces (the root face first) */
    {
        int64 rank = 0;

        each_for (int i = -1, (i < nseq), (i++))
        {
            GNode *f = i < 0 ? root : seq[i], *p = NULL;
            Datum v[10], *pv = palloc(npp * sizeof(Datum));
            bool n[10] = {false, false, false, false, false, true, true, true, true, true};
            int k = 0, dep = 0;
            bool depth_ok = true;

            if (i < 0 ? !rootface : !isface[i])
                continue;
            each_for (int j = 0, (j < npp), (j++))
                if (held_j(q, qbase, f, j))
                    pv[k++] = ObjectIdGetDatum(pp[j]);
            if (f == root)
                p = held_any(q, qbase, npp, rootpar) ? rootpar : NULL;
            else
            {
                GNode *x = f->parent ? f->parent : node_get(F, &f->parent_id);

                p = held_any(q, qbase, npp, x) || (x == root && !require_root) ? x : NULL;
                each_while ((x && x != root && x->st == NS_OK))
                {
                    depth_ok = depth_ok && held_any(q, qbase, npp, x);
                    dep++;
                    x = x->root ? NULL : (x->parent ? x->parent : node_get(F, &x->parent_id));
                }
                dep++;
            }
            v[0] = Int64GetDatum(++rank);
            v[1] = UUIDPGetDatum(&f->id);
            v[2] = Int32GetDatum(dep);
            n[2] = !depth_ok;
            v[3] = p ? UUIDPGetDatum(&p->id) : (Datum) 0;
            n[3] = !p;
            v[4] = PointerGetDatum(construct_array(pv, k, F->e_priv.typid, sizeof(Oid), true, TYPALIGN_INT));
            v[5] = v[6] = v[7] = v[8] = (Datum) 0;
            v[9] = !anon ? (Datum) 0 : i < 0 ? anon_root : anon[i];
            n[9] = !anon;
            tuplestore_putvalues(rsi->setResult, rsi->setDesc, v, n);
        }
    }
    MemoryContextDelete(work);
    return (Datum) 0;
}

/* Request admission reads only the keyed spine, actor declaration, and declared status. */
static void
end_actor_probe(Input *in, SysScanDesc scan)
{
    systable_endscan(scan);
    table_close(in->rel, NoLock);
}

PG_FUNCTION_INFO_V1(graph_actor_active);
Datum
graph_actor_active(PG_FUNCTION_ARGS)
{
    static const InDesc spine = {"entity", {[E_ID] = "id", [E_TYPE] = "entity_type"}, {{E_ID}}};
    static const InDesc declaration = {"entity_type_config", {
        [TC_TYPE] = "entity_type", [TC_ISACT] = "is_actor", [TC_SPEC] = "specialization_table",
        [TC_SCOL] = "authz_status_column", [TC_LK] = "lifecycle_kind"}, {{TC_TYPE}}};
    static const char *const detail_types[MAXC] = {[SP_ID] = "uuid", [SP_STATUS] = "text"};
    Input in = {0};
    Snapshot snapshot = graph_statement_snapshot();
    SysScanDesc scan;
    HeapTuple row;
    Datum id;
    Oid type, machine;
    char *table, *column, *state;
    bool null, live;

    if (PG_ARGISNULL(0))
        PG_RETURN_BOOL(false);
    id = PG_GETARG_DATUM(0);
    bind_input(&in, &spine, DT[I_ENTITY]);
    scan = scan_at(snapshot, &in, 0, 1, (KS[]) {{E_ID, 0, id}});
    row = scan_next(&in, scan);
    type = row ? fld_oid(&in, row, E_TYPE, &null) : InvalidOid;
    end_actor_probe(&in, scan);
    if (!OidIsValid(type))
        PG_RETURN_BOOL(false);

    bind_input(&in, &declaration, DT[I_ETC]);
    scan = scan_at(snapshot, &in, 0, 1, (KS[]) {{TC_TYPE, 0, ObjectIdGetDatum(type)}});
    row = scan_next(&in, scan);
    live = row && fld_bool(&in, row, TC_ISACT);
    table = live ? fld_text(&in, row, TC_SPEC) : NULL;
    column = live ? fld_text(&in, row, TC_SCOL) : NULL;
    machine = live ? fld_oid(&in, row, TC_LK, &null) : InvalidOid;
    end_actor_probe(&in, scan);
    if (!table || !column)
        PG_RETURN_BOOL(live);

    bind_input(&in, &(InDesc) {table, {[SP_ID] = "id", [SP_STATUS] = column}, {{SP_ID}}}, detail_types);
    scan = scan_at(snapshot, &in, 0, 1, (KS[]) {{SP_ID, 0, id}});
    row = scan_next(&in, scan);
    live = !row;
    state = row ? fld_text(&in, row, SP_STATUS) : NULL;
    end_actor_probe(&in, scan);
    /* A missing specialization row is live; a present row needs a declared principal state. */
    if (live)
        PG_RETURN_BOOL(true);
    if (!state || !OidIsValid(machine))
        PG_RETURN_BOOL(false);

    bind_input(&in, &D[I_LIFE], DT[I_LIFE]);
    scan = scan_at(snapshot, &in, 0, 2, (KS[]) {
        {LS_KIND, 0, ObjectIdGetDatum(machine)}, {LS_STATE, 0, CStringGetTextDatum(state)}});
    row = scan_next(&in, scan);
    live = row && fld_bool(&in, row, LS_PRINCIPAL);
    end_actor_probe(&in, scan);
    PG_RETURN_BOOL(live);
}

/* ---- the carrier: kind and liveness of an entity, read from its type's declared columns */
PG_FUNCTION_INFO_V1(authz_native_carrier);
Datum
authz_native_carrier(PG_FUNCTION_ARGS)
{
    MemoryContext work = graph_work_context(), old = MemoryContextSwitchTo(work);
    Frame *F = frame_begin(work);
    GNode *n = node_get(F, PG_GETARG_UUID_P(0));
    TupleDesc td;
    Datum v[2] = {0, 0}, result;
    bool nl[2] = {true, false};
    tv r;

    subj_new(F, n);
    each_while (((r = node_spec(F, n)) == TV_P))
        fetch_all(F);
    frame_end(F, old);
    if (r != TV_T)
    {
        MemoryContextDelete(work);
        PG_RETURN_NULL();
    }
    each_for (int i = 0, (n->kind >= 0 && i < F->e_kind.n), (i++))
        if (F->kind_code[i] == n->kind)
            v[0] = ObjectIdGetDatum(F->e_kind.oid[i]), nl[0] = false;
    v[1] = BoolGetDatum(n->live && n->type >= 0 && F->types[n->type].is_actor);   /* a non-actor (the platform) is not live */
    /* authz_carrier is guarded exact (two fields): the descriptor matches these two values */
    if (get_call_result_type(fcinfo, NULL, &td) != TYPEFUNC_COMPOSITE || td->natts != 2)
        elog(ERROR, "carrier result must be authz_carrier");
    result = HeapTupleGetDatum(heap_form_tuple(BlessTupleDesc(td), v, nl));
    MemoryContextDelete(work);
    PG_RETURN_DATUM(result);
}

/* ---- candidates and holders: subjects acting as themselves, evaluated independently for each target. A
 * candidate that is unknown or not live is denied; a validation refusal its own data cause denies it alone, logged. */

/* the subjects of the candidates (deduplicated) and their questions; sidx[i] = 0 for a denied candidate */
static void
cand_subjects(Frame *F, GNode **cand, int nc, int *sidx)
{
    each_for (int i = 0, (i < nc), (i++))
        if (cand[i])
            (void) node_ok(F, cand[i]);
    fetch_all(F);
    each_for (int i = 0, (i < nc), (i++))
        if (cand[i] && cand[i]->st == NS_OK)
            (void) node_spec(F, cand[i]);
    fetch_all(F);
    each_for (int i = 0, (i < nc), (i++))
    {
        Ent *e;

        sidx[i] = 0;
        if (!cand[i] || cand[i]->st != NS_OK || !cand[i]->live || cand[i]->type < 0 || !F->types[cand[i]->type].is_actor)
            continue;               /* only a live entity of an actor type acts (a non-actor's live bit is not liveness) */
        e = kget(F->kd, D_SUBJ, cand[i]->no, F->phase, 0);
        if (!e->i)
        {
            e->i = subj_new(F, cand[i]);
            F->S->soft = true;
            F->S->aud = class_aud(F, cand[i]->type, cand[i]->kind);
            F->n_cand++;
        }
        sidx[i] = e->i;
    }
}

static void
cands_eval(Frame *F, GNode *n, int *ps, Oid *poids, int np, GNode **cand, int nc, bool *allowed)
{
    int *sidx = palloc(Max(nc, 1) * sizeof(int)), nq = 0, kq = 0;
    Q *q = palloc(Max((Size) nc * np, 1) * sizeof(Q));

    phase_new(F);
    cand_subjects(F, cand, nc, sidx);
    each_for (int i = 0, (i < nc), (i++))
        each_for (int j = 0, (sidx[i] && j < np), (j++))
            q[nq++] = (Q) {sidx[i], n, ps[j], poids[j], ST_NONE};
    run(F, q, nq);

    each_for (int i = 0, (i < nc), (i++))
        each_for (int j = 0, (j < np), (j++))
            allowed[i * np + j] = sidx[i] && q[kq++].st == ST_T;
    pfree(q);
    pfree(sidx);
}

static GNode *
entry_target(FunctionCallInfo fcinfo, Frame **out, MemoryContext *work, MemoryContext *old)
{
    Frame *F;
    GNode *n;

    InitMaterializedSRF(fcinfo, 0);
    *work = graph_work_context();
    *old = MemoryContextSwitchTo(*work);
    F = *out = frame_begin(*work);
    n = node_get(F, PG_GETARG_UUID_P(0));
    admit(F, &n, 1, NULL, true);
    return n;
}

/* candidates: (node, privilege, candidates[]) -> one verdict per candidate, in input order */
PG_FUNCTION_INFO_V1(graph_candidates);
Datum
graph_candidates(PG_FUNCTION_ARGS)
{
    ReturnSetInfo *rsi = (ReturnSetInfo *) fcinfo->resultinfo;
    MemoryContext work, old;
    Frame *F;
    GNode *n, **cand;
    Datum *el;
    bool *nulls, *allowed;
    int nc, p;
    Oid poid;

    if (PG_ARGISNULL(0) || PG_ARGISNULL(1) || PG_ARGISNULL(2))
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE),
                        errmsg("candidates: node, privilege and candidates are required")));
    n = entry_target(fcinfo, &F, &work, &old);
    poid = PG_GETARG_OID(1);
    p = enum_idx(&F->e_priv, poid);
    deconstruct_array(PG_GETARG_ARRAYTYPE_P(2), UUIDOID, UUID_LEN, false, TYPALIGN_CHAR, &el, &nulls, &nc);
    cand = palloc(Max(nc, 1) * sizeof(GNode *));
    allowed = palloc0(Max(nc, 1) * sizeof(bool));
    each_for (int i = 0, (i < nc), (i++))
        cand[i] = nulls[i] ? NULL : node_get(F, DatumGetUUIDP(el[i]));
    cands_eval(F, n, &p, &poid, 1, cand, nc, allowed);
    frame_end(F, old);
    each_for (int i = 0, (i < nc), (i++))
    {
        Datum v[2] = {nulls[i] ? (Datum) 0 : el[i], BoolGetDatum(allowed[i])};
        bool nn[2] = {nulls[i], false};

        tuplestore_putvalues(rsi->setResult, rsi->setDesc, v, nn);
    }
    MemoryContextDelete(work);
    return (Datum) 0;
}


/* the caller's bound acting identity, the binding every product evaluator entry requires: public.authz_bound_identity()
 * refuses AKZ01 without one; without that function there is no binding at all, refused alike (fail closed) */
static void
bound_identity(void)
{
    Oid f = LookupFuncName(list_make2(makeString("public"), makeString("authz_bound_identity")), 0, NULL, true);

    if (!OidIsValid(f))
        ereport(ERROR, (errcode(ERRCODE_AUTHZ_NO_IDENTITY), errmsg("authorization needs a bound acting identity")));
    SPI_connect();
    SPI_execute("SELECT 1 FROM public.authz_bound_identity()", true, 0);
    SPI_finish();
}

/* holders (enumeration): for each type that can act, a probe (holds nothing, is nobody, no audience) asks the same
 * questions and records every (resource, role) pair and identity a verdict can ask; their holders (any type) and the
 * identities are the candidates of the exact answer loop */
PG_FUNCTION_INFO_V1(authz_holders);
Datum
authz_holders(PG_FUNCTION_ARGS)
{
    ReturnSetInfo *rsi = (ReturnSetInfo *) fcinfo->resultinfo;
    MemoryContext work, old;
    Frame *F;
    Datum *el, *mel, *tel;
    bool *nulls, *mnulls, *tnulls, *allowed;
    int np, ns, nt, *ps;
    Oid *poids;
    NodeList targets = {0}, cands = {0};
    Bitmapset *sm = NULL;
    bool with_cands;
    int (*ends)[2] = NULL;

    /* (1) the caller's bound acting identity, before any argument (HOLDERS-CONTRACT 1) */
    bound_identity();
    with_cands = PG_NARGS() > 3 && !PG_ARGISNULL(3);
    /* (2) the input shape, from the arguments alone: 22023 */
    if (PG_ARGISNULL(0))
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE), errmsg("holders: the targets are required")));
    array_of(PG_GETARG_DATUM(0), &tel, &tnulls, &nt);
    each_for (int i = 0, (i < nt), (i++))
        if (tnulls[i])
            ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE), errmsg("holders: the targets must not contain NULL")));
    if (PG_ARGISNULL(2))
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE), errmsg("holders: the subject matches are required")));
    array_of(PG_GETARG_DATUM(2), &mel, &mnulls, &ns);
    each_for (int i = 0, (i <= ns), (i++))
        if (i == ns ? ns == 0 : mnulls[i])
            ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE),
                            errmsg("holders: the subject matches must be a non-empty list without NULL")));
    if (PG_ARGISNULL(1))
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE), errmsg("holders: the privileges are required")));
    array_of(PG_GETARG_DATUM(1), &el, &nulls, &np);
    each_for (int i = 0, (i <= np), (i++))
        if (i == np ? np == 0 : nulls[i])
            ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE),
                            errmsg("holders: the privileges must be a non-empty list without NULL")));
    /* the privileges are a set: reduced to distinct values once, before any read */
    {
        int k = 0;

        each_for (int i = 0, (i < np), (i++))
        {
            bool dup = false;

            each_for (int j = 0, (j < k), (j++))
                dup = dup || el[j] == el[i];
            if (!dup)
                el[k++] = el[i];
        }
        np = k;
    }
    /* (3) the audience class would be every actor of an audience: 0A000, even for an unknown target; with a candidate
     * list (stage 2) the set is bounded, so every class is answerable and `matches` only selects the grants that count */
    each_for (int i = 0, (i < ns), (i++))
    {
        Oid m = DatumGetObjectId(mel[i]);

        if (!with_cands && !kw(m, "held") && !kw(m, "identity"))
            ereport(ERROR, (errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
                            errmsg("holders: the audience class would enumerate every actor of an audience")));
        sm = bms_add_member(sm, kw(m, "held") ? SM_HELD : kw(m, "identity") ? SM_IDENT : SM_AUD);
    }
    InitMaterializedSRF(fcinfo, 0);
    work = graph_work_context();
    old = MemoryContextSwitchTo(work);
    F = frame_begin(work);
    each_for (int i = 0, (i < nt), (i++))
        nl_push(&targets, node_get(F, DatumGetUUIDP(tel[i])));
    nl_uniq(F, &targets);
    each_for (int i = 0, (i < targets.n), (i++))
        (void) node_ok(F, targets.v[i]);
    fetch_all(F);
    /* (4) unknown targets contribute no rows. */
    nt = 0;
    each_for (int i = 0, (i < targets.n), (i++))
        if (targets.v[i]->st == NS_OK)
            targets.v[nt++] = targets.v[i];
    if (!nt)
    {
        frame_end(F, old);
        MemoryContextDelete(work);
        return (Datum) 0;
    }
    /* (5) an unsupported rule program or reached criterion: 0A000, before any result */
    if (F->q8 || F->q18)
        ereport(ERROR, (errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
                        errmsg(F->q8 ? "holders: a path-step condition tests an answer or step conditions read edges in a cycle"
                               : "nested criterion requirement")));
    ps = palloc(np * sizeof(int));
    poids = palloc(np * sizeof(Oid));
    {
        int kp = 0;

        each_for (int i = 0, (i < np), (i++))
        {
            int p = enum_idx(&F->e_priv, DatumGetObjectId(el[i]));

            if (p >= 0)
                ps[kp] = p, poids[kp++] = DatumGetObjectId(el[i]);
        }
        np = kp;
    }
    if (with_cands)
    {
        int nc;

        F->sm_grant = sm;           /* matches select the grants; their required criteria count whatever their class */
        array_of(PG_GETARG_DATUM(3), &el, &nulls, &nc);
        each_for (int i = 0, (i < nc), (i++))
            if (!nulls[i])
                nl_push(&cands, node_get(F, DatumGetUUIDP(el[i])));
    }
    else
    {
        Q *q = palloc(Max(np * F->e_type.n, 1) * sizeof(Q));

        F->sm_filter = sm;
        F->holders = true;
        ends = palloc0(((Size) nt + 1) * sizeof(*ends));
        /* Keep each target's candidates, while every probe shares the same keyed graph data. */
        each_for (int t = 0, (t < nt), (t++))
        {
            int nq = 0;

            F->first_subj = F->nsubj + 1;
            phase_new(F);
            each_for (int ty = 0, (ty < F->e_type.n), (ty++))
                if (F->types[ty].is_actor || F->types[ty].pcap)
                {
                    GNode *probe = MemoryContextAllocZero(work, sizeof(GNode));
                    int s;

                    probe->st = probe->spec_st = NS_OK, probe->type = ty, probe->kind = -1, probe->live = true;
                    node_number(F, probe);
                    s = subj_new(F, probe);
                    F->S->probe = true;
                    each_for (int i = 0, (i < np), (i++))
                        q[nq++] = (Q) {s, targets.v[t], ps[i], poids[i], ST_NONE};
                }
            run(F, q, nq);
            ends[t + 1][0] = F->asked.n;
            ends[t + 1][1] = F->asked_ident.n;
        }
        pfree(q);
        /* Queue the unique (resource, role) pairs from all targets before fetching their holders. */
        each_for (int i = 0, (i < F->asked.n), (i++))
        {
            NodeList *l;

            (void) list(F, D_HOLD, F->nodes[F->asked.k[i].n], F->asked.k[i].a, -1, &l);
        }
        fetch_all(F);
    }
    each_for (int t = 0, (t < nt), (t++))
    {
        GNode *n = targets.v[t];

        if (ends)
        {
            cands.n = 0;
            each_for (int i = ends[t][0], (i < ends[t + 1][0]), (i++))
            {
                NodeList *l;

                (void) list(F, D_HOLD, F->nodes[F->asked.k[i].n], F->asked.k[i].a, -1, &l);
                each_for (int j = 0, (j < l->n), (j++))
                    nl_push(&cands, l->v[j]);
            }
            each_for (int j = ends[t][1], (j < ends[t + 1][1]), (j++))
                nl_push(&cands, F->asked_ident.v[j]);
        }
        if (!cands.n)
            continue;
        nl_uniq(F, &cands);
        allowed = palloc(Max((Size) cands.n * np, 1) * sizeof(bool));
        F->first_subj = F->nsubj + 1;
        cands_eval(F, n, ps, poids, np, cands.v, cands.n, allowed);
        each_for (int j = 0, (j < np), (j++))
            each_for (int i = 0, (i < cands.n), (i++))
                if (allowed[i * np + j])
                {
                    Datum v[3] = {UUIDPGetDatum(&n->id), UUIDPGetDatum(&cands.v[i]->id), ObjectIdGetDatum(poids[j])};
                    bool nn[3] = {false, false, false};

                    tuplestore_putvalues(rsi->setResult, rsi->setDesc, v, nn);
                }
        pfree(allowed);
    }
    frame_end(F, old);
    MemoryContextDelete(work);
    return (Datum) 0;
}
