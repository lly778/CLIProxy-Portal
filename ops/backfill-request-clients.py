#!/usr/bin/env python3
"""Import missing client metadata for the last 100 CPA events per Portal user."""
import argparse
import sqlite3
from contextlib import closing
from pathlib import Path


def backfill(portal, cpamp, apply):
    mode = "rw" if apply else "ro"
    portal_uri = portal.resolve(strict=True).as_uri() + "?mode=" + mode
    source_uri = cpamp.resolve(strict=True).as_uri() + "?mode=ro"
    with closing(sqlite3.connect(portal_uri, uri=True, timeout=10)) as db:
        db.execute("PRAGMA foreign_keys=ON")
        db.execute("ATTACH DATABASE ? AS cpamp", (source_uri,))
        # Read the source before opening a write transaction on the live Portal.
        rows = db.execute("""
            WITH recent AS (
                SELECT e.event_hash, e.api_key_hash, e.user_agent,
                       row_number() OVER (
                           PARTITION BY k.user_id ORDER BY e.timestamp_ms DESC, e.id DESC
                       ) AS position
                FROM cpamp.usage_events e
                JOIN api_keys k ON k.key_hash = e.api_key_hash
                JOIN users u ON u.id = k.user_id
                WHERE u.status <> 'deleted' AND e.timestamp_ms >= u.created_at_ms
            )
            SELECT event_hash, api_key_hash, substr(trim(user_agent), 1, 512)
            FROM recent
            WHERE position <= 100 AND event_hash <> '' AND trim(user_agent) <> ''
        """).fetchall()
        db.execute("DETACH DATABASE cpamp")
        print(f"Eligible events: {len(rows)}")
        if apply:
            with db:
                db.executemany("""
                    INSERT INTO request_client_history(event_hash, api_key_hash, user_agent)
                    VALUES (?, ?, ?) ON CONFLICT(event_hash) DO NOTHING
                """, rows)
            print(f"Inserted: {db.total_changes}")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("portal", type=Path, help="Portal portal.db")
    parser.add_argument("cpamp", type=Path, help="CPAMP usage.sqlite (read-only)")
    parser.add_argument("--apply", action="store_true", help="insert missing entries")
    args = parser.parse_args()
    backfill(args.portal, args.cpamp, args.apply)
