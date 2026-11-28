#!/usr/bin/env python3
"""Controlled 1/10/100 experiment. Never logs or stores provider credentials.
Fetch one pool (100 endpoints), then reuse its same prefix across stages; no target retries.
"""
import argparse,collections,http.server,json,math,os,pathlib,statistics,threading,time,urllib.parse,urllib.request
p=argparse.ArgumentParser();p.add_argument('--server',default='http://127.0.0.1:8080');p.add_argument('--stages',default='1,10,100');p.add_argument('--output',default='artifacts/staged');p.add_argument('--timeout',type=int,default=20);p.add_argument('--proxy-ttl',type=int,default=60);p.add_argument('--target',default='https://www.google.com/');p.add_argument('--pause',type=float,default=0);p.add_argument('--response-mode',choices=['status_only','sample_body'],default='status_only');p.add_argument('--proxy-api',default='');args=p.parse_args()
stages=[int(n) for n in args.stages.split(',')];assert stages and all(1<=n<=2000 for n in stages)
out=pathlib.Path(args.output);out.mkdir(parents=True,exist_ok=True)
source=args.proxy_api or os.environ.get('PROXY_API_URL','')
if not source: raise SystemExit('PROXY_API_URL is required; start via env file or --proxy-api (do not put credentials in command lines)')
u=urllib.parse.urlsplit(source);q=urllib.parse.parse_qs(u.query);q['num']=[str(min(max(stages),1000))];source=urllib.parse.urlunsplit((u.scheme,u.netloc,u.path,urllib.parse.urlencode(q,doseq=True),''))
fetch_start=time.monotonic()
try:
 response=urllib.request.urlopen(source,timeout=30)
 data=response.read(1024*1024+1)
 if len(data)>1024*1024:raise ValueError('provider body too large')
 records=[line.strip() for line in data.decode().splitlines() if line.strip()]
 if not records or any(':' not in line for line in records):raise ValueError('provider returned no plain proxy records')
except Exception as error:raise SystemExit('provider fetch failed ('+type(error).__name__+'); URL/body suppressed')
provider_ms=(time.monotonic()-fetch_start)*1000
class Provider(http.server.BaseHTTPRequestHandler):
 def do_GET(self):
  count=int(urllib.parse.parse_qs(urllib.parse.urlsplit(self.path).query).get('num',[len(records)])[0]);body=('\n'.join(records[:count])+'\n').encode();self.send_response(200);self.send_header('Content-Length',str(len(body)));self.end_headers();self.wfile.write(body)
 def log_message(self,*args):pass
local=http.server.ThreadingHTTPServer(('127.0.0.1',0),Provider);threading.Thread(target=local.serve_forever,daemon=True).start()
url=f'http://127.0.0.1:{local.server_port}/proxies?num={len(records)}'
print(json.dumps({'event':'provider_ready','upstream_fetches':1,'pool_count':len(records),'fetch_ms':round(provider_ms,2),'target':args.target}),flush=True)
summary=[]
try:
 for n in stages:
  if time.monotonic()-fetch_start >= args.proxy_ttl-min(5,args.proxy_ttl/10):
   raise SystemExit('upstream proxy pool reached safe TTL; stop staged experiment and fetch a fresh pool')
  req={'total':n,'concurrency':n,'proxy_count':min(n,len(records)),'proxy_api_url':url,'target_url':args.target,'timeout_seconds':args.timeout,'max_attempts':1,'proxy_ttl_seconds':args.proxy_ttl,'response_mode':args.response_mode}
  started=time.monotonic();run=json.load(urllib.request.urlopen(urllib.request.Request(args.server+'/api/runs',json.dumps(req).encode(),{'Content-Type':'application/json'}),timeout=10))
  while run['status']=='running':
   time.sleep(.1);run=json.load(urllib.request.urlopen(args.server+'/api/runs/'+run['id'],timeout=10))
  elapsed=time.monotonic()-started;lat=sorted(t['latency_ms'] for t in run['tasks']);pct=lambda p:lat[max(0,math.ceil(p*len(lat))-1)]
  codes=collections.Counter(t.get('error_code','') for t in run['tasks'])
  result={'response_mode':run.get('response_mode'),'concurrency':n,'duration_seconds':round(elapsed,3),'execution_ms':run.get('execution_ms'),'prefetch_ms':run.get('prefetch_ms'),'start_spread_ms':run.get('start_spread_ms'),'succeeded':run['succeeded'],'failed':run['failed'],'http_statuses':dict(collections.Counter(t['http_status'] for t in run['tasks'])),'errors':dict(codes),'latency_ms':{'min':lat[0],'p50':pct(.5),'p95':pct(.95),'p99':pct(.99),'max':lat[-1]},'peak_active':run['peak_active'],'peak_requesting':run['peak_requesting'],'resources':run['resources']}
  (out/f'{n}.json').write_text(json.dumps({'summary':result,'run':run},ensure_ascii=False,indent=2));summary.append(result);print(json.dumps(result,ensure_ascii=False),flush=True)
  if args.pause:time.sleep(args.pause)
finally:
 local.shutdown();local.server_close()
(out/'summary.json').write_text(json.dumps({'upstream_fetches':1,'pool_count':len(records),'provider_fetch_ms':provider_ms,'stages':summary},ensure_ascii=False,indent=2))
