"""Engine driver of link-resolver: one `python3 -I driver.py` process per call.

Protocol: one JSON request on stdin (engineRequest in services/engine.go) and
one JSON line on stdout. Everything else the engine prints goes to stderr,
which the resolver drops; the resolver reads the last line of stdout.

The text of an exception never leaves the driver: it carries the request
address. A refusal is a class, the HTTP status and the type name of the root
cause, nothing more.

As a script the driver first caps its own address space at MEMORY_LIMIT, so
a run that grows dies alone, not the container with the server and the other
runs (ruling R27).

yt-dlp 2026.12.06 behaviour this file relies on:
- allowed_extractors are matched with re.fullmatch without case and a leading
  '-' excludes (YoutubeDL.py:928-943, utils/_utils.py:5287-5314), so names
  are re.escape'd; with no suitable extractor extract_info reports
  "No suitable extractor" (YoutubeDL.py:1719-1721);
- an extractor that returns nothing makes extract_info None
  (extractor/common.py:760-762, YoutubeDL.py:1870-1872); a video without
  formats is "No video formats found!" (YoutubeDL.py:1188-1194, :2960);
- `best` keeps formats with video and audio (YoutubeDL.py:2586-2627);
  `~=` is re.search (:2232-2252);
- `format` may be a function of ctx (:257-259, :817-820); with download=False
  the chosen format's fields are copied into info (:3151-3152);
- _calc_headers drops Cookie (:2684-2693), so the cookie comes from
  cookiejar.get_cookie_header (cookies.py:1405-1409);
- urllib: a timeout is TransportError with cause TimeoutError
  (networking/_urllib.py:373-380, :458-464), a refused CONNECT is ProxyError,
  a subclass of TransportError; HTTPError.status (networking/exceptions.py:57-73);
- YTDLP_NO_PLUGINS (plugins.py:197), set by the resolver;
- every page, JSON and XML an extractor downloads is read by
  InfoExtractor._webpage_read_content(urlh, ...) (extractor/common.py:972,
  :1032, :2207, urlh always positional), which answers its text; urlh.url is
  the address after redirects (networking/common.py:543, _urllib.py:312)
  (gone_pages).
"""
import contextlib
import json
import re
import resource
import ssl
import sys
import urllib.parse

import yt_dlp
from yt_dlp.extractor.common import InfoExtractor
from yt_dlp.networking.exceptions import HTTPError, TransportError
from yt_dlp.utils import GeoRestrictedError, UnsupportedError

HONEST_UA = 'Webtor/1 (+https://webtor.io)'
SELECTOR = "best[protocol=https][ext~='^(mp4|m4v|mov|webm)$']"
FORMAT_SORT = ['vcodec:h264', 'res']
MEMORY_LIMIT = 512 << 20

HTTP_CLASSES = {429: 'rate_limited', 401: 'refused', 403: 'refused', 404: 'unavailable', 410: 'unavailable'}

# Contract §1.3, items 1-6. "requested format" goes ahead of item 4: the
# engine's own message is "Requested format is not available". The third
# field is the reason of an unsupported call (services/classes.go).
TEXT_CLASSES = (
    (('unsupported url', 'no suitable extractor'), 'unsupported', 'no_extractor'),
    (('rate limit', 'too many requests'), 'rate_limited', ''),
    (('log in', 'login', 'sign in', 'registered users', 'cookies'), 'login', ''),
    (('requested format',), 'no_format', ''),
    (('not available', 'unavailable', 'removed', 'private', 'does not exist'), 'unavailable', ''),
    (('no video', 'no formats', 'not a video'), 'unsupported', 'no_video'),
)


def params(req: dict) -> dict:
    p = {
        'skip_download': True,
        'noplaylist': True,
        'playlist_items': '1-21',
        'cachedir': False,
        'socket_timeout': 10,
        'geo_bypass': False,
        # escaped: a dot in a name is a dot (ruling R8)
        'allowed_extractors': [re.escape(x) for x in req['extractors']],
        'proxy': req['proxy'],
        'quiet': True,
        'no_warnings': True,
        'noprogress': True,
        'format_sort': FORMAT_SORT,
        'format': locate_selector(req['fmt']) if req.get('fmt') else SELECTOR,
    }
    # the honest UA unless the rule asks for the engine's own
    if req.get('ua') != 'default':
        p['http_headers'] = {'User-Agent': HONEST_UA}
    return p


def locate_selector(fmt: str):
    """The format fmt of an entry, else its last one: a neighbour in a set
    without fmt must not fail the whole extraction. Go checks the match."""
    def select(ctx):
        return [f for f in ctx['formats'] if f.get('format_id') == fmt][:1] or ctx['formats'][-1:]
    return select


def chain(exc: BaseException) -> list:
    nodes = [exc]
    while len(nodes) < 16:
        n = nodes[-1]
        nxt = (getattr(n, 'exc_info', None) or (None, None))[1]
        if nxt is n or not isinstance(nxt, BaseException):
            nxt = getattr(n, 'cause', None)
        if not isinstance(nxt, BaseException):
            nxt = n.__cause__
        if nxt is None:
            break
        nodes.append(nxt)
    return nodes


def classify(exc: BaseException) -> tuple[str, int, str, str]:
    """The class, the HTTP status, the root cause's type name and, for
    unsupported, the reason: which rule matched, never the text."""
    nodes = chain(exc)
    status = next((n.status for n in reversed(nodes) if isinstance(n, HTTPError)), 0)
    root = type(nodes[-1]).__name__
    for i in reversed(range(len(nodes))):
        n = nodes[i]
        if isinstance(n, UnsupportedError):
            return 'unsupported', status, root, 'no_extractor'
        if isinstance(n, GeoRestrictedError):
            return 'geo', status, root, ''
        if isinstance(n, HTTPError) and n.status in HTTP_CLASSES:
            return HTTP_CLASSES[n.status], status, root, ''
        if isinstance(n, HTTPError) and n.status >= 500:
            # a platform outage, transient as the CDN's 5xx (ruling R4); the
            # text pass would read "Service Unavailable" as a removed post
            return 'network', status, root, ''
        if isinstance(n, TransportError):
            timeout = any(isinstance(m, TimeoutError) for m in nodes[i:])
            return ('timeout' if timeout else 'network'), status, root, ''
    msg = str(exc).lower()
    for markers, cls, reason in TEXT_CLASSES:
        if any(m in msg for m in markers):
            return cls, status, root, reason
    return 'broken', status, root, ''


# The classes a gone marker may turn into unavailable: the extractor made
# nothing of the page. Every other class (rate_limited, refused, network,
# timeout, geo, login, no_format) is the platform's or the network's own word
# and stands, so the breaker still sees a throttle or a refusal.
GONE_CLASSES = ('unsupported', 'broken')


def page_of(address: str) -> tuple:
    """A page by host and path: scheme, port and query aside, as the post's
    embed frame is its address with a query."""
    u = urllib.parse.urlsplit(address)
    return u.hostname, u.path


@contextlib.contextmanager
def gone_pages(markers: list, post: str):
    """A list that gets an item once the post's own page holds one of the
    rule's gone markers: the platform says the post is not there. The post's
    page is one the engine read from the host and path of post, after
    redirects; a linked page, a preview or a redirect elsewhere does not
    count."""
    hit = []
    read = InfoExtractor._webpage_read_content
    page = page_of(post)

    def watched(self, urlh, *args, **kwargs):
        content = read(self, urlh, *args, **kwargs)
        if isinstance(content, str) and page_of(urlh.url) == page and any(m in content for m in markers):
            hit.append(True)
        return content
    if markers:
        InfoExtractor._webpage_read_content = watched
    try:
        yield hit
    finally:
        InfoExtractor._webpage_read_content = read


def _str(v) -> str:
    return '' if v is None else str(v)


def entry(info: dict, ydl) -> dict:
    url = _str(info.get('url'))
    return {
        'id': _str(info.get('id')),
        'display_id': _str(info.get('display_id')),
        'channel_id': _str(info.get('channel_id')),
        'uploader_id': _str(info.get('uploader_id')),
        'webpage_url': _str(info.get('webpage_url')),
        'title': _str(info.get('title'))[:512],
        'description': _str(info.get('description'))[:300],
        'duration': int(info.get('duration') or 0),
        'format_id': _str(info.get('format_id')),
        'url': url,
        'ext': _str(info.get('ext')),
        'protocol': _str(info.get('protocol')),
        'thumbnail': _str(info.get('thumbnail')),
        # as the engine gave them; Go keeps the allowed ones
        'headers': dict(info.get('http_headers') or {}),
        # the engine's jar raises on an empty url
        'cookie': (ydl.cookiejar.get_cookie_header(url) or '') if url else '',
    }


def extract(req: dict) -> dict:
    if not req.get('proxy'):
        # without the proxy the engine would dial past the address filter
        raise ValueError('no proxy')
    with yt_dlp.YoutubeDL(params(req)) as ydl, gone_pages(req.get('gone') or [], req['url']) as gone:
        try:
            info = ydl.extract_info(req['url'], download=False)
        except Exception as e:
            cls, status, exc, reason = classify(e)
            if gone and cls in GONE_CLASSES:  # the extractor failed on the page of a post that is not there
                cls, reason = 'unavailable', ''
            return {'class': cls, 'status': status, 'exc': exc, 'reason': reason}
        if info is None:
            # the extractor fits the address but gave nothing, as one that
            # finds no video in the post may, or one on the platform's page
            # of a post that is not there (a gone marker)
            if gone:
                return {'class': 'unavailable', 'status': 0, 'exc': '', 'reason': ''}
            return {'class': 'unsupported', 'status': 0, 'exc': '', 'reason': 'no_result'}
        if info.get('_type') in ('playlist', 'multi_video'):
            return {'set': True, 'entries': [entry(e, ydl) for e in info.get('entries') or [] if e]}
        return {'set': False, 'entries': [entry(info, ydl)]}


def main() -> int:
    out = sys.stdout
    sys.stdout = sys.stderr
    try:
        req = json.load(sys.stdin)
        op = req.get('op', '')
        if op == 'version':
            reply = {'version': yt_dlp.version.__version__,
                     'ca': ssl.create_default_context().cert_store_stats()['x509_ca']}
        elif op == 'extractors':
            reply = {'extractors': sorted(ie.IE_NAME.lower() for ie in yt_dlp.extractor.gen_extractor_classes())}
        else:
            reply = extract(req)
    except Exception as e:
        reply = {'class': 'broken', 'status': 0, 'exc': type(e).__name__}
    finally:
        sys.stdout = out
    out.write(json.dumps(reply) + '\n')
    out.flush()
    return 0


if __name__ == '__main__':
    # Where the limit cannot be set the driver fails, and the call is broken.
    resource.setrlimit(resource.RLIMIT_AS, (MEMORY_LIMIT, MEMORY_LIMIT))
    sys.exit(main())
