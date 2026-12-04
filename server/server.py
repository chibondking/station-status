"""
Central status server for the station status page.

Responsibilities:
  - Accept POST /api/report from agents running on shack computers (auth via
    shared bearer token).
  - Serve GET /api/status with the current, computed view (including
    online/offline determination) for the frontend to poll.
  - Serve the static frontend page.

Run:
  pip install fastapi uvicorn
  API_TOKEN=changeme python3 server.py
"""

import os
import json
import time
import datetime
import subprocess
import threading
from typing import Dict, Any, List, Optional

from fastapi import FastAPI, Header, HTTPException, Request
from fastapi.responses import FileResponse, JSONResponse, PlainTextResponse
from fastapi.staticfiles import StaticFiles
from starlette.exceptions import HTTPException as StarletteHTTPException

# ---- Config (env vars, with defaults for local testing) -------------------

API_TOKEN = os.environ.get("STATUS_API_TOKEN", "changeme")
# How long (seconds) since an agent's last report before we call it Offline.
# This is independent of how often frequency actually changes -- agents send
# periodic heartbeats even when nothing has changed, specifically so this
# threshold has something fresh to check against.
OFFLINE_THRESHOLD_SECONDS = float(os.environ.get("STATUS_OFFLINE_THRESHOLD", "20"))
HOST = os.environ.get("STATUS_HOST", "0.0.0.0")
PORT = int(os.environ.get("STATUS_PORT", "8000"))

# docs_url / redoc_url / openapi_url off: FastAPI publishes /docs, /redoc
# and /openapi.json by default, and on a public hostname that hands any
# visitor a browsable map of the API -- including POST /api/report, the
# authenticated ingest route. Nothing here needs a schema explorer: the
# only clients are the agent and this project's own page, and the routes
# are documented in the README. (CJ, 2026-10-11, after finding them live
# on remote.wt2p.us.)
app = FastAPI(docs_url=None, redoc_url=None, openapi_url=None)

# ---- In-memory state --------------------------------------------------
# station_id -> {
#   "name": str,
#   "last_report_at": float (epoch seconds),
#   "last_worked": {       # the agent's last-worked add-on (optional);
#       "call": str,       # absent entirely when the agent doesn't send it
#       "mode": Optional[str],
#       "band": Optional[str],  # a band NAME ("20M"); the agent masks the
#                               # QSO's frequency the way contest_mode does
#       "at": str,         # the QSO's own time, UTC ISO-8601
#       "source": str,     # "qrzero" -- which integration it came in on
#   },
#   "radios": {
#       radio_id: {
#           "label": str,
#           "freq_hz": Optional[int],
#           "band": Optional[str],   # set instead of freq_hz when the agent
#                                    # is in contest_mode -- the exact freq
#                                    # never leaves the shack LAN, only the
#                                    # band name ("40M")
#           "mode": Optional[str],
#           "operator": Optional[str],
#           "connected": bool,   # was the agent's data source (TCI/N1MM) connected
#           "tx": bool,          # transmitting right now. Only the TCI path
#                                # can set this -- see agent/main.go; N1MM
#                                # and DXLog always send false, because
#                                # <RadioInfo> says where a radio is tuned,
#                                # not whether it's keyed
#           "smeter_dbm": Optional[int],  # signal level in dBm, from
#                                # POST /api/smeter (TCI agents with
#                                # "smeter" on); "_smeter_at" is when it
#                                # landed. Absent until one arrives.
#           "source": str,       # "tci" | "n1mm" | etc, informational
#       }
#   }
# }
_state: Dict[str, Dict[str, Any]] = {}
_lock = threading.Lock()


def _clip(value: Any, limit: int) -> Optional[str]:
    """A trimmed string of at most `limit` characters, or None.

    Reports are authenticated, but the values inside a last-worked come
    from an ADIF record off the shack LAN, so the one thing worth enforcing
    centrally is that a callsign can't arrive as a kilobyte of anything.
    """
    if not isinstance(value, str):
        return None
    value = value.strip()
    return value[:limit] or None


def _smeter(value: Any) -> Optional[int]:
    """A plausible S-meter reading in whole dBm, or None.

    bool is excluded explicitly (it's an int in Python), and anything
    outside -200..+50 dBm is a bug or garbage, not a signal.
    """
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return None
    if not -200 <= value <= 50:
        return None
    return int(round(value))


def _check_auth(authorization: Optional[str]):
    expected = f"Bearer {API_TOKEN}"
    if authorization != expected:
        raise HTTPException(status_code=401, detail="bad or missing token")


@app.post("/api/report")
async def report(request: Request, authorization: Optional[str] = Header(None)):
    _check_auth(authorization)
    payload = await request.json()

    station_id = payload.get("station_id")
    if not station_id:
        raise HTTPException(status_code=400, detail="station_id required")

    station_name = payload.get("station_name", station_id)
    radios_in = payload.get("radios", [])

    now = time.time()
    with _lock:
        station = _state.setdefault(station_id, {"name": station_name, "radios": {}})
        station["name"] = station_name
        station["last_report_at"] = now

        # "Last station worked" is pass-through: the agent on the shack
        # computer is what listens for ADIF records (its adif.go) and
        # decides what a QSO is. Nothing here parses ADIF, and there is no
        # UDP port or ADIF endpoint on this server -- same rule the N1MM
        # path follows. All this does is hold the last one reported and
        # hand it to the page, with the lengths capped because the values
        # originate from whatever logger is on that LAN.
        last_worked = payload.get("last_worked")
        if isinstance(last_worked, dict) and last_worked.get("call"):
            station["last_worked"] = {
                "call": _clip(last_worked.get("call"), 20),
                "mode": _clip(last_worked.get("mode"), 12),
                "band": _clip(last_worked.get("band"), 12),
                "at": _clip(last_worked.get("at"), 40),
                "source": _clip(last_worked.get("source"), 20),
            }

        radios = station["radios"]
        for r in radios_in:
            rid = r.get("id")
            if not rid:
                continue
            radios[rid] = {
                "label": r.get("label", rid),
                "freq_hz": r.get("freq_hz"),
                "band": r.get("band"),
                "mode": r.get("mode"),
                "operator": r.get("operator"),
                "connected": bool(r.get("connected", False)),
                # bool() with a False default, so an older agent build that
                # doesn't send "tx" at all reports as not transmitting
                # rather than erroring or storing None.
                "tx": bool(r.get("tx", False)),
                "source": r.get("source", "unknown"),
                "_last_report_at": now,
                # The meter has its own feed (/api/smeter); a status
                # report doesn't carry one, so keep the last reading.
                "smeter_dbm": (radios.get(rid) or {}).get("smeter_dbm"),
                "_smeter_at": (radios.get(rid) or {}).get("_smeter_at", 0.0),
            }

    return {"ok": True}


# A meter reading older than this isn't shown: the agent posts one every
# second or so (at most every 5 s -- it switches the feed off beyond that),
# so this many seconds of silence means the feed has stopped.
SMETER_STALE_SECONDS = 5.0


@app.post("/api/smeter")
async def smeter(request: Request, authorization: Optional[str] = Header(None)):
    """The agent's fast S-meter feed: {station_id, radios: [{id, smeter_dbm}]}.

    Only updates radios the status report already created -- a meter
    reading on its own doesn't make a radio appear on the page.
    """
    _check_auth(authorization)
    payload = await request.json()
    now = time.time()
    with _lock:
        station = _state.get(payload.get("station_id"))
        if not station:
            return {"ok": True}
        for r in payload.get("radios", []):
            radio = station["radios"].get(r.get("id")) if isinstance(r, dict) else None
            if radio is None:
                continue
            radio["smeter_dbm"] = _smeter(r.get("smeter_dbm"))
            radio["_smeter_at"] = now

    return {"ok": True}


def _build_stations_snapshot() -> List[Dict[str, Any]]:
    """The online/offline-computed view -- shared by /api/status (the
    frontend's own poll) and /api/health (a summarized count for an
    external monitor), so the two can never drift on what "online" means.
    Caller holds _lock.
    """
    now = time.time()
    out: List[Dict[str, Any]] = []
    for station_id, station in _state.items():
        station_stale = (now - station["last_report_at"]) > OFFLINE_THRESHOLD_SECONDS
        radios_out = []
        for rid, r in station["radios"].items():
            radio_stale = (now - r["_last_report_at"]) > OFFLINE_THRESHOLD_SECONDS
            is_online = r["connected"] and not station_stale and not radio_stale
            radios_out.append({
                "id": rid,
                "label": r["label"],
                "freq_hz": r["freq_hz"] if is_online else None,
                "band": r.get("band") if is_online else None,
                "mode": r["mode"] if is_online else None,
                "operator": r["operator"] if is_online else None,
                # Gated on is_online for the same reason freq_hz is: a
                # transmit state is a claim about this instant, and the
                # moment we stop hearing from an agent we no longer know
                # it. Left latched, a station whose agent died while a
                # radio was keyed would show [TX] indefinitely.
                "tx": bool(r.get("tx", False)) if is_online else False,
                # Same: a signal level is a claim about this instant, and
                # a stopped feed (agent restarted with it off) goes blank.
                "smeter_dbm": r.get("smeter_dbm")
                if is_online and (now - r.get("_smeter_at", 0.0)) <= SMETER_STALE_SECONDS
                else None,
                "source": r["source"],
                "status": "online" if is_online else "offline",
            })
        out.append({
            "station_id": station_id,
            "station_name": station["name"],
            "radios": radios_out,
            # Not blanked when the station goes offline, unlike the radio
            # rows: a radio's frequency is a claim about right now, while a
            # logged QSO is a dated fact that stays true. It carries its own
            # UTC timestamp, which the page shows, so a reader can see for
            # themselves whether it was a minute or a month ago.
            "last_worked": station.get("last_worked"),
        })
    return out


@app.get("/api/status")
async def status():
    with _lock:
        stations = _build_stations_snapshot()
    return JSONResponse({"stations": stations, "server_time": time.time()})


@app.get("/api/health")
async def health():
    """For an external monitor (the ops dashboard), not the frontend.

    Unlike contestscore's /api/health, this process has almost no internal
    state to go wrong independent of the data it's reporting -- there's no
    database, no socket to bind, just an in-memory dict behind a lock. So
    `status` here is close to "did this request complete at all" (FastAPI
    wouldn't have routed here otherwise), and the genuinely useful signal
    is the online/offline breakdown itself -- a monitor that only checked
    "does the process respond" would never notice every station going
    quiet, since that failure is entirely in the agents, not this server.
    """
    now = time.time()
    with _lock:
        stations = _build_stations_snapshot()
        last_report = {sid: st["last_report_at"] for sid, st in _state.items()}

    radios_total = 0
    radios_online = 0
    per_station = []
    for station in stations:
        age = now - last_report.get(station["station_id"], 0.0)
        in_use = sum(1 for r in station["radios"] if r["status"] == "online")
        radios_total += len(station["radios"])
        radios_online += in_use
        # One entry per station the server has heard from since it started
        # -- the ops dashboard's "reporting stations" list (ops
        # docs/design/67). "online" on a radio means someone's on it (in
        # use), the same word the status page's pill is keyed off.
        per_station.append({
            "station_id": station["station_id"],
            "station_name": station["station_name"],
            "reporting": age <= OFFLINE_THRESHOLD_SECONDS,
            "last_report_age_sec": round(age, 1),
            "radios_total": len(station["radios"]),
            "radios_in_use": in_use,
            "radios_tx": sum(1 for r in station["radios"] if r["tx"]),
        })

    return JSONResponse({
        "status": "ok",
        # Stations heard from within the offline threshold. Until
        # 2026-12-04 this was every station seen since the server started,
        # quiet ones included; that count is stations_known now.
        "stations_reporting": sum(1 for s in per_station if s["reporting"]),
        "stations_known": len(per_station),
        "radios_total": radios_total,
        "radios_online": radios_online,
        "offline_threshold_seconds": OFFLINE_THRESHOLD_SECONDS,
        "stations": per_station,
    })


# ---- Deploy metadata (for the frontend footer's "deployed at" line) -------
# Lets a viewer tell at a glance whether they're looking at a cached/stale
# page: this only changes when the service is actually restarted/redeployed,
# never on its own. deploy-info.json (git-ignored, optionally written at
# deploy time) wins if present; otherwise we fall back to this process's own
# start time, which for this project's "git pull + systemctl restart" deploy
# flow *is* the moment of deploy.
_PROCESS_STARTED_AT = datetime.datetime.now(datetime.timezone.utc).isoformat()
_DEPLOY_INFO_PATH = os.path.join(os.path.dirname(__file__), "deploy-info.json")
# The repo-root VERSION file is the one version for both halves: the agent
# build stamps it into the binary (see agent/main.go), and it's reported
# here, so a station's agent can be matched against the server it talks to.
_VERSION_PATH = os.path.join(os.path.dirname(__file__), "..", "VERSION")


def _read_version() -> Optional[str]:
    try:
        with open(_VERSION_PATH) as f:
            return f.read().strip() or None
    except OSError:
        return None


def _git_short_commit() -> Optional[str]:
    try:
        out = subprocess.run(
            ["git", "rev-parse", "--short", "HEAD"],
            cwd=os.path.dirname(__file__),
            capture_output=True,
            text=True,
            timeout=2,
        )
        return (out.stdout.strip() or None) if out.returncode == 0 else None
    except Exception:
        return None


def _compute_version_info() -> Dict[str, Any]:
    try:
        with open(_DEPLOY_INFO_PATH) as f:
            data = json.load(f)
        if not isinstance(data, dict):
            data = {}
    except (OSError, ValueError):
        data = {}
    return {
        "version": _read_version(),
        "commit": data.get("commit") or _git_short_commit(),
        "deployedAt": data.get("deployedAt") or _PROCESS_STARTED_AT,
    }


# Computed once: the commit and process start time don't change without a
# restart, and a per-request git subprocess would stall uvicorn's single
# event loop (blocking every client's /api/status poll while it runs).
_VERSION_INFO = _compute_version_info()


@app.get("/api/version")
async def version():
    """Version and when this instance was last deployed, shown in the page footer."""
    return _VERSION_INFO


# ---- 404s ---------------------------------------------------------------
# Two different kinds of caller want two different answers:
#   - a person who mistyped a URL gets the styled page (static/404.html),
#     not `{"detail":"Not Found"}`, which is what a browser used to see
#     for /foo and which advertises "there's a JSON API here" to anyone
#     poking around;
#   - an API client gets a small JSON body, because an HTML page in
#     response to GET /api/whatever is useless to the agent and to curl.
# The split is on the path, so adding an API route never changes which
# kind of 404 it produces.

_static_dir = os.path.join(os.path.dirname(__file__), "static")
_404_PATH = os.path.join(_static_dir, "404.html")


def _is_api_path(path: str) -> bool:
    return path == "/api" or path.startswith("/api/")


@app.exception_handler(StarletteHTTPException)
async def http_exception_handler(request: Request, exc: StarletteHTTPException):
    """Styled page for a browser's 404, JSON for everything else.

    This catches the StaticFiles mount's own 404 as well as the API
    routes', since the mount runs inside this app's exception middleware.
    Every non-404 status (401 from a bad token, 400 from a report with no
    station_id) keeps FastAPI's normal JSON shape -- those are only ever
    seen by the agent, and changing them would break its logging.
    """
    if exc.status_code != 404:
        return JSONResponse({"detail": exc.detail}, status_code=exc.status_code)
    if _is_api_path(request.url.path):
        return JSONResponse({"detail": "not found"}, status_code=404)
    if os.path.exists(_404_PATH):
        return FileResponse(_404_PATH, status_code=404, media_type="text/html")
    return PlainTextResponse("404 Not Found", status_code=404)


# An unknown /api/... path has to be a real route, not just an exception
# handler: the StaticFiles mount below is greedy AND, with html=True,
# answers its own 404s by serving 404.html -- so without these routes the
# mount, not the handler, decides what an API client sees, and `curl
# /api/typo` gets a page of HTML. Declared after every real API route, so
# they only ever catch what nothing else wanted. Bare "/api" needs its own
# entry: "/api/{rest:path}" doesn't match a path with no trailing slash.
_API_404_METHODS = ["GET", "POST", "PUT", "PATCH", "DELETE", "HEAD"]


@app.api_route("/api", methods=_API_404_METHODS)
@app.api_route("/api/", methods=_API_404_METHODS)
async def api_root_not_found():
    return JSONResponse({"detail": "not found"}, status_code=404)


@app.api_route("/api/{rest:path}", methods=_API_404_METHODS)
async def api_not_found(rest: str):
    return JSONResponse({"detail": "not found"}, status_code=404)


# Serve the frontend (index.html + assets) from ../server/static. Mounted
# last: it matches everything, so anything above wins over it.
app.mount("/", StaticFiles(directory=_static_dir, html=True), name="static")


if __name__ == "__main__":
    import uvicorn
    uvicorn.run(app, host=HOST, port=PORT)
