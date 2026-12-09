.DEFAULT_GOAL := all
PG_CONFIG ?= /usr/lib/postgresql/18/bin/pg_config
AUTHZ_TARGET_ARCH ?= $(shell dpkg --print-architecture)
AUTHZ_HEADER_DIR ?= $(shell $(PG_CONFIG) --includedir-server)
PG_VERSION := $(word 2,$(shell $(PG_CONFIG) --version))
ifneq ($(PG_VERSION),18.6)
$(error authz v0.1 requires PostgreSQL 18.6 headers, found $(PG_VERSION))
endif

EXTENSION = authz_v01_native
MODULE_big = algebra_native_v01
OBJS = kernel.o
DATA = authz_v01_native--0.1.sql
DATA_built = authz_v01_native.build
PG_CFLAGS = -std=gnu11 -Wall -Wextra -Werror -Wno-unused-parameter

authz_v01_native.build: kernel.c Makefile
	set -eu; test -n "$(AUTHZ_POSTGRES_PACKAGE)"; \
	{ printf '%s\n' 'kernel_reference=graph-core-5a8a37f8fae82f9a82f1c113f0f547970c80c3abe0e80c2be35d569c5e204054'; \
	  $(PG_CONFIG) --version; $(PG_CONFIG) --configure; \
	  printf 'postgres_package=%s\n' "$(AUTHZ_POSTGRES_PACKAGE)"; \
	  printf 'build_architecture=%s\n' "$$(dpkg --print-architecture)"; \
	  printf 'target_architecture=%s\n' "$(AUTHZ_TARGET_ARCH)"; \
	  sha256sum kernel.c "$(AUTHZ_HEADER_DIR)/pg_config.h"; } > $@

PGXS := $(shell $(PG_CONFIG) --pgxs)
include $(PGXS)
