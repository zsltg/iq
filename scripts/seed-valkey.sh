#!/usr/bin/env bash
# Seed the local Valkey (from compose.yaml) with the example dataset of
# seed-redis.sh, plus a valkey-search index over the book hashes, so `iq` and
# `iq exec FT.SEARCH` have something to explore. The data is ephemeral:
# `docker compose down` discards it. Re-run any time to reset.
#
# The script does not run FLUSHALL. On Valkey, FLUSHALL and FLUSHDB also drop
# the search index definitions. So the script deletes its own keys and index
# by name, and leaves the other keys of the database alone.
set -euo pipefail

cli() { docker compose exec -T valkey valkey-cli "$@"; }

if ! cli ping >/dev/null 2>&1; then
  echo "Valkey is not reachable. Start it first: docker compose up -d --wait valkey" >&2
  exit 1
fi

# FT.DROPINDEX fails when the index does not exist, which is the normal case on
# the first run.
cli FT.DROPINDEX books-idx >/dev/null 2>&1 || true

cli >/dev/null <<'EOF'
DEL catalog:name books:count book:1 book:2 book:3 book:4 stock:1 stock:2 stock:3 stock:4
DEL genre:programming genre:architecture cart:alice bestsellers searches session:alice orders store:profile
SET catalog:name "iq Bookshop"
SET books:count 4
HSET book:1 title "The Go Programming Language" author "Donovan and Kernighan" year 2015 price 39
HSET book:2 title "Designing Data-Intensive Applications" author "Martin Kleppmann" year 2017 price 45
HSET book:3 title "A Philosophy of Software Design" author "John Ousterhout" year 2018 price 20
HSET book:4 title "Clean Code" author "Robert C. Martin" year 2008 price 35
SET stock:1 12
SET stock:2 7
SET stock:3 0
SET stock:4 25
SADD genre:programming 1 3 4
SADD genre:architecture 2 3
RPUSH cart:alice 2 3 3 1
ZADD bestsellers 320 1 540 2 210 3 480 4
RPUSH searches "go concurrency" "distributed systems" "refactoring"
SET session:alice tok_abc123 EX 3600
XADD orders 1-1 book 2 qty 1 customer alice
XADD orders 2-1 book 4 qty 2 customer bob
XADD orders 3-1 book 1 qty 1 customer alice
JSON.SET store:profile $ '{"address":{"city":"Budapest","street":"Book St 1"},"hours":{"weekday":"9-18","weekend":"10-14"},"channels":["web","store"]}'
FT.CREATE books-idx ON HASH PREFIX 1 book: SCHEMA title TEXT author TAG year NUMERIC price NUMERIC
EOF

# valkey-search fills a new index in the background, so a search right after
# FT.CREATE can return no documents. Wait until all four books are indexed.
# INKEYS counts only the four seeded keys, so other book: hashes in the
# database do not change the count.
for _ in $(seq 1 50); do
  docs=$(cli FT.SEARCH books-idx '@year:[0 +inf]' INKEYS 4 book:1 book:2 book:3 book:4 NOCONTENT LIMIT 0 0 | head -n 1 | tr -dc '0-9')
  [ "${docs:-0}" = 4 ] && break
  sleep 0.2
done
if [ "${docs:-0}" != 4 ]; then
  echo "The search index books-idx did not index the four books in time." >&2
  exit 1
fi

count=$(cli DBSIZE | tr -dc '0-9')
echo "Seeded example data: ${count} keys and the search index books-idx." \
  "Try: iq '.[\"book:2\"]', iq exec FT.SEARCH books-idx '@year:[2016 +inf]'"
