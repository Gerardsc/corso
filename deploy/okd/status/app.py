#!/usr/bin/env python3
"""Corso-status (LAB, ns corso): wat is er van elke vriend bewaard, liep de nachtrun goed, hoe vol is de QNAP.

Bronnen (alleen lezen):
  - CronJob corso-overzicht (elk uur): logs van zijn containers lijst-exchange / lijst-onedrive = `corso backup list --json`
  - Jobs van CronJob corso-vrienden (de nachtrun 02:30): gelukt/mislukt, in welke stap
  - logs van hun exchange/onedrive-stap (sinds 11-12): elke backup die een run afrondt staat daar meteen in
    ("completed backup"), dus de tabel loopt niet meer achter op corso-overzicht (2x per dag)
  - /repo (de QNAP-share, alleen-lezen gemount): vulling via statvfs
Paden: /  (pagina)   /status.json  (voor de Signal-controle op de ai-VM)   /healthz
"""
import datetime as dt, html, json, os, ssl, time, urllib.parse, urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

NS = "corso"
SA = "/var/run/secrets/kubernetes.io/serviceaccount"
API = "https://kubernetes.default.svc"
VRIENDEN = [v.strip() for v in os.environ.get("VRIENDEN", "").split(",") if v.strip()]
SOORTEN = [("exchange", "Mail, agenda, contacten"), ("onedrive", "OneDrive")]
MAX_UREN = float(os.environ.get("MAX_UREN", "36"))      # ouder dan dit = probleem
VOL_PROCENT = float(os.environ.get("VOL_PROCENT", "85"))
TITEL = os.environ.get("TITEL", "Microsoft 365")                 # paginatitel: "Corso - backup <TITEL>"
OPSLAG_NAAM = os.environ.get("OPSLAG_NAAM", "repository")        # naam van de opslag in de pagina
TZ = dt.timezone(dt.timedelta(hours=1))                 # alleen voor weergave; NL-wintertijd/zomertijd zie onder

def nl(t):
    if not t: return "-"
    try:
        from zoneinfo import ZoneInfo
        t = t.astimezone(ZoneInfo("Europe/Amsterdam"))
    except Exception:
        t = t.astimezone(TZ)
    return ["ma", "di", "wo", "do", "vr", "za", "zo"][t.weekday()] + t.strftime(" %d-%m %H:%M")

def tijd(s):
    if not s or s.startswith("0001"): return None
    s = s.replace("Z", "+00:00")
    if "." in s:                                        # Go geeft nanoseconden; Python wil max. 6 cijfers
        a, b = s.split(".", 1); n = len(b) - len(b.lstrip("0123456789")); frac, rest = b[:n], b[n:]
        s = f"{a}.{frac[:6]}{rest}"
    return dt.datetime.fromisoformat(s)

def k8s(pad, ruw=False):
    ctx = ssl.create_default_context(cafile=f"{SA}/ca.crt")
    req = urllib.request.Request(API + pad, headers={"Authorization": "Bearer " + open(f"{SA}/token").read().strip()})
    with urllib.request.urlopen(req, context=ctx, timeout=20) as r:
        b = r.read()
    return b.decode(errors="replace") if ruw else json.loads(b)

def jobs_van(cronjob):
    js = [j for j in k8s(f"/apis/batch/v1/namespaces/{NS}/jobs")["items"]
          if any(o.get("name") == cronjob for o in j["metadata"].get("ownerReferences", []))
          or j["metadata"]["name"].startswith(cronjob + "-handmatig") or (cronjob == "corso-vrienden" and j["metadata"]["name"] == "corso-eerste")]
    return sorted(js, key=lambda j: j["metadata"]["creationTimestamp"], reverse=True)

def pod_van(job):
    ps = k8s(f"/api/v1/namespaces/{NS}/pods?labelSelector=job-name%3D{job['metadata']['name']}")["items"]
    return ps[0] if ps else None

def json_uit_log(tekst):
    i = tekst.find("[")
    if i < 0: return []
    try: return json.loads(tekst[i:tekst.rfind("]") + 1])
    except Exception: return []

# Per pod+container wat al gelezen is, zodat een log van tientallen MB niet elke minuut opnieuw binnenkomt:
# alleen de regels sinds de vorige keer (sinceTime), en een afgelopen container nooit meer.
RUNLOG = {}

def runlog(pod, c):
    """Backups die een run in stap c heeft gestart/afgerond, uit de log van die stap."""
    naam = pod["metadata"]["name"]
    st = RUNLOG.setdefault((naam, c), {"since": None, "klaar": {}, "mislukt": {}, "gestart": {}, "af": False})
    if st["af"]: return st
    cs = {x["name"]: x for x in pod["status"].get("initContainerStatuses", []) + pod["status"].get("containerStatuses", [])}
    state = cs.get(c, {}).get("state", {})
    if "running" not in state and "terminated" not in state: return st   # stap nog niet begonnen
    q = f"/api/v1/namespaces/{NS}/pods/{naam}/log?container={c}&timestamps=true"
    if st["since"]: q += "&sinceTime=" + urllib.parse.quote(st["since"])
    try: tekst = k8s(q, ruw=True)
    except Exception: return st
    for regel in tekst.splitlines():
        ts, _, rest = regel.partition(" ")
        if ts[:2] == "20": st["since"] = ts[:19] + "Z"     # sinceTime rekent in hele seconden; dubbele regels vallen weg via de dicts
        if "running backup" not in rest and "completed backup" not in rest: continue
        try: j = json.JSONDecoder().raw_decode(rest[rest.index("{"):])[0]   # na de JSON kan nog tekst staan (bv. bij een fout)
        except Exception: continue
        wie = j.get("resource_owner_name") or j.get("resource_owner_selected")
        if not wie: continue
        if "completed backup" not in rest:
            # alleen de startregel zelf; foutregels beginnen ook met "running backup: ..."
            if "\trunning backup\t" in rest: st["gestart"][wie] = ts
            continue
        r = j.get("results") or {}
        if j.get("failure") is None and r.get("backupID"):   # FailAfterRecovery: elke fout maakt failure != null
            st["klaar"][wie] = {"protectedResourceName": wie, "status": "Completed", "uitRun": True,
                                "stats": {"endedAt": r.get("completedAt"), "itemsWritten": r.get("itemsWritten"), "itemsRead": r.get("itemsRead"),
                                          "bytesUploaded": r.get("bytesUploaded"), "errorCount": 0}}
            st["mislukt"].pop(wie, None)
        else:
            st["mislukt"][wie] = ts
    if "terminated" in state: st["af"] = True
    return st

def verzamel():
    s = {"gemaakt": dt.datetime.now(dt.timezone.utc).isoformat(), "problemen": [], "vrienden": {}, "runs": [], "opslag": {}}
    p = s["problemen"]

    # 1. nachtruns
    runs = jobs_van("corso-vrienden")
    for j in runs[:10]:
        st = j.get("status", {}); r = {"naam": j["metadata"]["name"], "start": st.get("startTime"), "eind": st.get("completionTime")}
        if st.get("succeeded"): r["uitkomst"] = "gelukt"
        elif st.get("failed"):  r["uitkomst"] = "mislukt"
        elif st.get("active"):  r["uitkomst"] = "bezig"
        else:                   r["uitkomst"] = "onbekend"
        pod = pod_van(j) if r["uitkomst"] in ("mislukt", "bezig") else None
        if pod:
            for c in pod["status"].get("initContainerStatuses", []) + pod["status"].get("containerStatuses", []):
                t = c.get("state", {}).get("terminated")
                if r["uitkomst"] == "mislukt" and t and t.get("exitCode", 0) != 0:
                    r["stap"] = c["name"]; r["reden"] = t.get("reason", "")
                    if c["name"] == "controle":   # sinds 07-12: exchange/onedrive blokkeren elkaar niet meer
                        try:
                            regel = [x for x in k8s(f"/api/v1/namespaces/{NS}/pods/{pod['metadata']['name']}/log?container=controle", ruw=True).splitlines() if "MISLUKT" in x]
                            if regel: r["stap"] = regel[-1].replace("MISLUKT:", "").strip()
                        except Exception: pass
                    break
                if r["uitkomst"] == "bezig" and "running" in c.get("state", {}):
                    r["stap"] = c["name"]; break
        s["runs"].append(r)
    eerste_klaar = any(r["uitkomst"] in ("gelukt", "mislukt") for r in s["runs"])
    if s["runs"] and s["runs"][0]["uitkomst"] == "mislukt":
        r = s["runs"][0]; p.append(f"nachtrun {nl(tijd(r['start']))} mislukt in stap {r.get('stap','?')}")
    if eerste_klaar and runs:
        laatste = tijd(runs[0]["metadata"]["creationTimestamp"])
        if (dt.datetime.now(dt.timezone.utc) - laatste).total_seconds() > 26 * 3600:
            p.append(f"er is sinds {nl(laatste)} geen nachtrun meer gestart")

    # 2. wat er bewaard is (laatste geslaagde overzicht-job)
    backups = {k: [] for k, _ in SOORTEN}; s["overzicht_van"] = None
    for j in jobs_van("corso-overzicht"):
        if not j.get("status", {}).get("succeeded"): continue
        pod = pod_van(j)
        if not pod: continue
        for k, _ in SOORTEN:
            try: backups[k] = json_uit_log(k8s(f"/api/v1/namespaces/{NS}/pods/{pod['metadata']['name']}/log?container=lijst-{k}", ruw=True))
            except Exception as e: s.setdefault("fouten", []).append(f"log lijst-{k}: {e}")
        s["overzicht_van"] = j["status"].get("completionTime"); break
    if eerste_klaar and s["overzicht_van"] and (dt.datetime.now(dt.timezone.utc) - tijd(s["overzicht_van"])).total_seconds() > 13 * 3600:   # overzicht draait 08:45 en 20:45
        p.append(f"overzicht is verouderd (laatst {nl(tijd(s['overzicht_van']))})")

    # 2b. wat de recente runs zelf al hebben afgerond (nieuwer dan het overzicht); en per account de stand van de lopende run
    s["run_accounts"] = None; s["actief"] = {}
    for j in runs[:3]:
        pod = pod_van(j)
        if not pod: continue
        bezig_run = bool(j.get("status", {}).get("active"))
        for k, _ in SOORTEN:
            st = runlog(pod, k)
            backups[k] = backups[k] + list(st["klaar"].values())
            if bezig_run and j is runs[0]:
                fase = "af" if st["af"] else ("bezig" if st["gestart"] else "wacht")
                s["actief"][k] = {"fase": fase, "mislukt": dict(st["mislukt"]),
                                  "bezig": sorted(w for w in st["gestart"] if w not in st["klaar"] and w not in st["mislukt"])}
            if bezig_run and s["runs"] and s["runs"][0]["naam"] == j["metadata"]["name"] and s["runs"][0].get("stap") == k:
                s["run_accounts"] = {"stap": k, "totaal": len(VRIENDEN), "klaar": sorted(st["klaar"]), "mislukt": sorted(st["mislukt"]),
                                     "bezig": sorted(w for w in st["gestart"] if w not in st["klaar"] and w not in st["mislukt"])}

    nu = dt.datetime.now(dt.timezone.utc)
    for v in VRIENDEN:
        s["vrienden"][v] = {}
        for k, _ in SOORTEN:
            mijn = [b for b in backups[k] if v.lower() in (str(b.get("protectedResourceName", "")).lower(), str(b.get("owner", "")).lower(), str(b.get("protectedResourceID", "")).lower())]
            mijn.sort(key=lambda b: b.get("stats", {}).get("endedAt") or "", reverse=True)
            ok = [b for b in mijn if str(b.get("status", "")).lower().replace(" ", "") in ("completed", "nodata")]   # NoData = niets te bewaren, ook goed
            l = ok[0] if ok else None; st = (l or {}).get("stats", {})
            e = {"aantal": len(mijn), "laatste": st.get("endedAt"), "items": st.get("itemsWritten"), "gelezen": st.get("itemsRead"),
                 "bytes": st.get("bytesUploaded"), "fouten": st.get("errorCount"), "status": (mijn[0].get("status") if mijn else None)}
            s["vrienden"][v][k] = e
            e["nu"] = celstatus(s["actief"].get(k), v)
            if not eerste_klaar: continue
            if not l:
                if e["nu"] in ("bezig", "volgt"): s.setdefault("loopt", {}).setdefault(k, []).append(v)
                else: s.setdefault("nooit", {}).setdefault(k, []).append(v)
            else:
                uren = (nu - tijd(e["laatste"])).total_seconds() / 3600
                if uren > MAX_UREN: p.append(f"{v}: laatste {k}-backup is {uren:.0f} uur oud")
                if e["fouten"]: p.append(f"{v}: {e['fouten']} fouten in de laatste {k}-backup")

    for k, t in SOORTEN:
        if s.get("nooit", {}).get(k): p.append(f"{t}: nog nooit geslaagd voor {kort(s['nooit'][k])}")

    # 3. opslag
    try:
        f = os.statvfs("/repo"); tot = f.f_blocks * f.f_frsize; vrij = f.f_bavail * f.f_frsize
        s["opslag"] = {"totaal": tot, "vrij": vrij, "procent": round(100 * (tot - vrij) / tot, 1)}
        if s["opslag"]["procent"] > VOL_PROCENT: p.append(f"opslag {OPSLAG_NAAM} is {s['opslag']['procent']}% vol")
    except Exception as e:
        p.append(f"opslag niet leesbaar: {e}")
    # 4. inventaris (sinds 08-12): omvang per account in Microsoft 365, gemeten vlak voor de backup
    s["inventaris"] = None
    for j in runs[:5]:
        pod = pod_van(j)
        if not pod: continue
        try:
            regel = [x for x in k8s(f"/api/v1/namespaces/{NS}/pods/{pod['metadata']['name']}/log?container=inventaris", ruw=True).splitlines() if x.startswith("INVENTARIS-JSON ")]
        except Exception: continue
        if regel:
            s["inventaris"] = json.loads(regel[-1][len("INVENTARIS-JSON "):]); break
    try:   # sinds 11-12 bewaart de run de meting ook op de backupschijf, dan overleeft hij een herstart
        with open("/repo/status/inventaris.json") as f: bewaard = json.load(f)
        if not s["inventaris"] or bewaard.get("tijd", "") > s["inventaris"].get("tijd", ""): s["inventaris"] = bewaard
    except Exception: pass
    s["wacht_op_eerste"] = not eerste_klaar
    return s

def kort(l): return ", ".join(x.split("@")[0] + "@" for x in l)

def celstatus(a, v):
    """Wat de lopende run nu met dit account doet voor deze soort: bezig, volgt, mislukt of None."""
    if not a: return None
    if v in a["bezig"]: return "bezig"
    if v in a["mislukt"]: return "mislukt"
    if a["fase"] == "wacht": return "volgt"
    return None

def gb(b): return "-" if b is None else (f"{b/1e12:.2f} TB" if b >= 1e12 else f"{b/1e9:.1f} GB" if b >= 1e8 else f"{b/1e6:.0f} MB").replace(".", ",")
def getal(n): return f"{n:,}".replace(",", ".")

VOORTGANG = "http://corso-voortgang.corso.svc:8080/voortgang.json"
def voortgang():
    """Live voortgang van de lopende run (alleen als die met het webvoortgang-image draait)."""
    try:
        with urllib.request.urlopen(VOORTGANG, timeout=4) as r: v = json.loads(r.read())
    except Exception: v = None
    st = status(); bezig = next((r for r in st["runs"] if r["uitkomst"] == "bezig"), None)
    return {"bezig": bezig, "live": v, "accounts": st.get("run_accounts") if bezig else None}

CSS = """body{margin:0;font-family:'Segoe UI Variable','Segoe UI',system-ui,Arial,sans-serif;background:#f3f3f3;color:#1b1b1b}
.w{max-width:1000px;margin:0 auto;padding:24px}h1{font-size:22px;font-weight:600;margin:0 0 16px}
.c{background:#fff;border:1px solid #ececec;border-radius:12px;padding:20px 22px;margin-bottom:16px;box-shadow:0 1px 3px rgba(0,0,0,.05)}
.c h2{font-size:15px;font-weight:600;margin:0 0 12px}.m{padding:12px 16px;border-radius:8px;font-size:14px}
.groen{background:#e6f4ea}.rood{background:#fce8e6}.geel{background:#fef7e0}.grijs{background:#f1f3f4;color:#616161}
table{width:100%;border-collapse:collapse;font-size:14px}th{text-align:left;font-size:12px;color:#616161;font-weight:600;padding:6px 8px;border-bottom:1px solid #ececec}
td{padding:8px;border-bottom:1px solid #f4f4f4;vertical-align:top}td.n,th.n{text-align:right;font-variant-numeric:tabular-nums}
.b{height:10px;background:#eee;border-radius:5px;overflow:hidden;margin:4px 0 10px}.b i{display:block;height:100%;background:#0067C0}
.k{display:flex;justify-content:space-between;font-size:14px}.d{color:#616161;font-size:12px}"""

def inventaris(s):
    i = s.get("inventaris")
    if not i: return '<div class="c"><h2>Omvang in Microsoft 365</h2><div class="d">Nog niet gemeten.</div></div>'
    def fout(f):
        if not f: return ""
        if f.startswith("404"): return "geen mailbox (geen licentie of verwijderd)"
        if f.startswith("423"): return "OneDrive geblokkeerd door Microsoft"
        return html.escape(f[:80])
    r = []; t = [0, 0, 0, 0]
    for a in i["accounts"]:
        m, o = a["mailbox"], a["onedrive"]; t[0] += m["bytes"]; t[1] += m["items"]; t[2] += o["bytes"]; t[3] += o["items"]
        opm = " &middot; ".join(x for x in (fout(m.get("fout")), fout(o.get("fout"))) if x)
        r.append(f'<tr{" class=rood" if opm else ""}><td>{html.escape(a["account"])}</td><td class="n">{gb(m["bytes"])}</td><td class="n">{getal(m["items"])}</td><td class="n">{gb(o["bytes"])}</td><td class="n">{getal(o["items"])}</td><td>{opm}</td></tr>')
    r.append(f'<tr><td><b>Totaal</b></td><td class="n"><b>{gb(t[0])}</b></td><td class="n"><b>{getal(t[1])}</b></td><td class="n"><b>{gb(t[2])}</b></td><td class="n"><b>{getal(t[3])}</b></td><td></td></tr>')
    return ('<div class="c"><h2>Omvang in Microsoft 365 <span class="d">gemeten ' + nl(tijd(i["tijd"])) + '</span></h2><table><tr><th>Account</th><th class="n">Mail</th><th class="n">Mailitems</th><th class="n">OneDrive</th><th class="n">Bestanden</th><th></th></tr>'
            + "".join(r) + "</table></div>")

def pagina(s):
    nu = dt.datetime.now(dt.timezone.utc); rij = []
    for v, ks in s["vrienden"].items():
        cel = []
        for k, _ in SOORTEN:
            e = ks[k]; t = tijd(e["laatste"])
            if not t:
                kl, tekst = {"bezig": ("geel", "bezig"), "volgt": ("grijs", "volgt in deze run"),
                             "mislukt": ("rood", "mislukt in deze run")}.get(e.get("nu"), ("grijs" if s["wacht_op_eerste"] else "rood", "nog geen backup"))
            else:
                uren = (nu - t).total_seconds() / 3600
                kl = "rood" if uren > MAX_UREN or e["fouten"] else "groen"
                tekst = nl(t) + (f" &middot; <b>{e['fouten']} fouten</b>" if e["fouten"] else "") + (" &middot; nu bezig" if e.get("nu") == "bezig" else "")
            cel.append(f'<td class="{kl}">{tekst}</td>')
        rij.append(f"<tr><td>{html.escape(v)}</td>{''.join(cel)}</tr>")
    runs = "".join(f'<tr><td>{nl(tijd(r["start"]))}</td><td>{nl(tijd(r["eind"]))}</td><td class="{ {"gelukt":"groen","mislukt":"rood","bezig":"geel"}.get(r["uitkomst"],"grijs") }">{r["uitkomst"]}'
                   + (f' &middot; {html.escape(r.get("stap",""))}' if r.get("stap") else "") + "</td></tr>" for r in s["runs"][:5]) or '<tr><td colspan="3">nog geen run</td></tr>'
    o = s["opslag"]
    opslag = (f'<div class="k"><span>{gb(o["totaal"]-o["vrij"])} van {gb(o["totaal"])}</span><span>{gb(o["vrij"])} vrij</span></div>'
              f'<div class="b"><i style="width:{o["procent"]}%"></i></div>') if o else "niet leesbaar"
    loopt = " &middot; ".join(f"{t}: {html.escape(kort(s['loopt'][k]))}" for k, t in SOORTEN if s.get("loopt", {}).get(k))
    loopt = f'<div class="m geel" style="margin-top:8px">Eerste backup loopt nu &mdash; {loopt}</div>' if loopt else ""
    if s["problemen"]: kop = '<div class="m rood">' + "<br>".join(html.escape(x) for x in s["problemen"]) + "</div>" + loopt
    elif loopt: kop = loopt.replace(' style="margin-top:8px"', "")
    elif s["wacht_op_eerste"]: kop = '<div class="m grijs">Wacht op de eerste run.</div>'
    else: kop = '<div class="m groen">Alles in orde.</div>'
    return f"""<!DOCTYPE html><html lang="nl"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Corso - backup {html.escape(TITEL)}</title><style>{CSS}</style></head><body><div class="w">
<h1>Microsoft 365-backup (Corso) &mdash; {len(s["vrienden"])} accounts</h1>
<div class="c"><h2>Backup nu</h2><div id="vg" class="d">laden&hellip;</div></div>
<div class="c"><h2>Status</h2>{kop}</div>
<div class="c"><h2>Laatste geslaagde backup per account</h2><table><tr><th>Account</th>{''.join(f"<th>{t}</th>" for _, t in SOORTEN)}</tr>{''.join(rij)}</table></div>
{inventaris(s)}
<div class="c"><h2>Runs</h2><table><tr><th>Start</th><th>Klaar</th><th>Uitkomst</th></tr>{runs}</table></div>
<div class="c"><h2>Opslag {html.escape(OPSLAG_NAAM)}</h2>{opslag}</div>
<div class="d">Bijgewerkt {nl(tijd(s["gemaakt"]))}</div></div>
<script>
function n(x){{return Math.round(x).toLocaleString('nl-NL')}}
function mb(b){{return b>=1e9?(b/1e9).toFixed(1).replace('.',',')+' GB':n(b/1e6)+' MB'}}
function p(a,b){{return b>0?Math.min(100,a/b*100):0}}
function rest(m){{if(m==null)return '&mdash;';var t=new Date(Date.now()+m*6e4);return (m<60?n(m)+' min':Math.floor(m/60)+' u '+n(m%60)+' min')+' <span class="d">('+t.toLocaleString('nl-NL',{{weekday:'short',hour:'2-digit',minute:'2-digit'}})+')</span>'}}
function laad(){{fetch('voortgang.json',{{cache:'no-store'}}).then(r=>r.json()).then(function(j){{
 var e=document.getElementById('vg');
 if(!j.bezig){{e.innerHTML='Geen backup bezig. Volgende run: 02:30.';return}}
 var st=new Date(j.bezig.start), kop='Bezig sinds '+st.toLocaleString('nl-NL',{{weekday:'short',hour:'2-digit',minute:'2-digit'}})+' &middot; stap <b>'+(j.bezig.stap||'?')+'</b>';
 var v=j.live;
 if(!v){{e.innerHTML=kop+'<br>Deze run is gestart met de oude versie zonder voortgangsmeter; de meting werkt vanaf de volgende run.';return}}
 var h=kop+'<div class="k" style="margin-top:12px"><span>Items</span><span>'+n(v.items_klaar)+' van '+n(v.items_totaal)+' ('+p(v.items_klaar,v.items_totaal).toFixed(0)+'%)</span></div><div class="b"><i style="width:'+p(v.items_klaar,v.items_totaal)+'%"></i></div>'
  +'<div class="k"><span>Gegevens</span><span>'+mb(v.bytes_klaar)+(v.bytes_totaal>0?' van '+mb(v.bytes_totaal)+' ('+p(v.bytes_klaar,v.bytes_totaal).toFixed(0)+'%)':' (totaal vooraf onbekend bij mail)')+'</span></div><div class="b"><i style="width:'+p(v.bytes_klaar,v.bytes_totaal)+'%"></i></div>'
  +'<table><tr><th>Snelheid over</th><th class="n">items/min</th><th class="n">MB/min</th><th>klaar over (items)</th><th>klaar over (MB)</th></tr>';
 v.vensters.forEach(function(w){{h+='<tr><td>laatste '+w.minuten+' min'+(w.volledig?'':' <span class="d">(loopt korter)</span>')+'</td><td class="n">'+n(w.items_per_min)+'</td><td class="n">'+w.mb_per_min.toFixed(1).replace('.',',')+'</td><td>'+rest(w.rest_min_items)+'</td><td>'+rest(w.rest_min_mb)+'</td></tr>'}});
 var a=j.accounts, ah='';
 if(a){{var kort=function(l){{return l.map(function(x){{return x.split('@')[0]+'@'}}).join(', ')}};
  ah='<div class="k" style="margin-top:12px"><span>Accounts klaar</span><span>'+a.klaar.length+' van '+a.totaal+'</span></div><div class="b"><i style="width:'+p(a.klaar.length,a.totaal)+'%"></i></div>'
   +(a.bezig.length?'<div class="d">Bezig: '+kort(a.bezig)+'</div>':'')+(a.mislukt.length?'<div class="d" style="color:#c5221f">Mislukt: '+kort(a.mislukt)+'</div>':'');}}
 e.innerHTML=h+'</table>'+ah;
}}).catch(function(){{document.getElementById('vg').textContent='voortgang niet op te halen'}})}}
laad();setInterval(laad,30000);setTimeout(function(){{location.reload()}},300000);
</script></body></html>"""

CACHE = {"t": 0, "s": None}
def status():
    if time.time() - CACHE["t"] > 60 or CACHE["s"] is None:
        CACHE["s"] = verzamel(); CACHE["t"] = time.time()
    return CACHE["s"]

class H(BaseHTTPRequestHandler):
    def stuur(self, code, type_, body):
        b = body.encode(); self.send_response(code); self.send_header("Content-Type", type_)
        self.send_header("Content-Length", str(len(b))); self.end_headers(); self.wfile.write(b)
    def do_GET(self):
        try:
            if self.path == "/healthz": return self.stuur(200, "text/plain", "ok")
            if self.path.startswith("/voortgang.json"): return self.stuur(200, "application/json", json.dumps(voortgang()))
            if self.path.startswith("/status.json"): return self.stuur(200, "application/json", json.dumps(status(), indent=1))
            if self.path in ("/", "/index.html"): return self.stuur(200, "text/html; charset=utf-8", pagina(status()))
            self.stuur(404, "text/plain", "niet gevonden")
        except Exception as e:
            self.stuur(500, "text/plain", f"fout: {e}")
    def log_message(self, *a): pass

ThreadingHTTPServer(("", int(os.environ.get("PORT", "8080"))), H).serve_forever()
