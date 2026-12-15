import contextlib
import io
import json
import resource
import runpy
import socket
import sys
import unittest
from unittest import mock

import yt_dlp
from yt_dlp.extractor.common import InfoExtractor
from yt_dlp.networking.common import Response
from yt_dlp.networking.exceptions import HTTPError, ProxyError, TransportError
from yt_dlp.utils import DownloadError, ExtractorError, GeoRestrictedError, UnsupportedError

import driver

REQ = {'url': 'https://video.example.org/p/1', 'extractors': ['examplevideo'], 'ua': 'honest',
       'proxy': 'http://127.0.0.1:9', 'fmt': ''}


class FakeJar:
    def get_cookie_header(self, url):
        if not url:
            raise ValueError('unknown url type')  # as the engine's jar
        return 'sid=1'


class FakeYDL:
    cookiejar = FakeJar()

    def __init__(self, info, noise=False):
        self.info, self.noise = info, noise

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False

    def extract_info(self, url, download=True):
        assert download is False
        if self.noise:
            print('noise')
        return self.info


def fake(info, noise=False):
    return mock.patch.object(driver.yt_dlp, 'YoutubeDL', lambda params: FakeYDL(info, noise))


REAL_YDL = yt_dlp.YoutubeDL


def engine_with(result):
    """The real engine with one extractor of posts video.example.org/p/<id>
    whose extraction returns result, without network."""
    class ExampleIE(InfoExtractor):
        IE_NAME = 'examplevideo'
        _VALID_URL = r'https://video\.example\.org/p/(?P<id>\d+)'

        def _real_extract(self, url):
            return result

    def ydl(params):
        y = REAL_YDL(params)
        y.add_info_extractor(ExampleIE())
        return y
    return mock.patch.object(driver.yt_dlp, 'YoutubeDL', ydl)


# The post's own page as an extractor may read it: REQ's address with a query.
POST_PAGE = 'https://video.example.org/p/1?embed=1'


def engine_page(page, result, reads=None):
    """engine_with, whose extractor first downloads pages through the engine's
    own reading of a page (no network), then returns or raises result. reads
    are (the address a read came from after redirects, its text), in order;
    by default one read of page from POST_PAGE."""
    reads = reads or [(POST_PAGE, page)]

    class ExampleIE(InfoExtractor):
        IE_NAME = 'examplevideo'
        _VALID_URL = r'https://video\.example\.org/p/(?P<id>\d+)'

        def _request_webpage(self, url_or_request, video_id, *args, **kwargs):
            address, text = next(self.answers)
            return Response(io.BytesIO(text.encode()), address, {'Content-Type': 'text/html; charset=utf-8'})

        def _real_extract(self, url):
            self.answers = iter(reads)
            for _ in reads:
                self._download_webpage(url, '1')
            if isinstance(result, BaseException):
                raise result
            return result

    def ydl(params):
        y = REAL_YDL(params)
        y.add_info_extractor(ExampleIE())
        return y
    return mock.patch.object(driver.yt_dlp, 'YoutubeDL', ydl)


def wrapped(root, msg='x'):
    """DownloadError over ExtractorError(msg, cause=root), as YoutubeDL raises them."""
    try:
        try:
            raise root
        except BaseException as r:
            raise ExtractorError(msg, cause=r)
    except ExtractorError as ee:
        return DownloadError('ERROR: ' + str(ee), sys.exc_info())


def text(msg):
    try:
        raise ExtractorError(msg, expected=True)
    except ExtractorError as ee:
        return DownloadError('ERROR: ' + str(ee), sys.exc_info())


def http(status):
    return HTTPError(Response(io.BytesIO(), 'https://example.org/', {}, status=status))


def closed_port():
    with socket.socket() as s:
        s.bind(('127.0.0.1', 0))
        return s.getsockname()[1]


def run_main(stdin):
    out, err = io.StringIO(), io.StringIO()
    with mock.patch.object(sys, 'stdin', io.StringIO(stdin)), \
            mock.patch.object(sys, 'stdout', out), mock.patch.object(sys, 'stderr', err):
        driver.main()
    return out.getvalue(), err.getvalue()


def quiet_extract(req):
    with contextlib.redirect_stderr(io.StringIO()):
        return driver.extract(req)


class DriverTest(unittest.TestCase):
    def test_resolve_params(self):
        p = driver.params(REQ)
        self.assertEqual(p, {
            'skip_download': True, 'noplaylist': True, 'playlist_items': '1-21', 'cachedir': False,
            'socket_timeout': 10, 'geo_bypass': False, 'allowed_extractors': ['examplevideo'],
            'proxy': 'http://127.0.0.1:9', 'quiet': True, 'no_warnings': True, 'noprogress': True,
            'format_sort': ['vcodec:h264', 'res'], 'format': driver.SELECTOR,
            'http_headers': {'User-Agent': 'Webtor/1 (+https://webtor.io)'},
        })
        self.assertEqual(driver.SELECTOR, "best[protocol=https][ext~='^(mp4|m4v|mov|webm)$']")
        self.assertNotIn('playlistend', p)

    def test_default_ua(self):
        self.assertNotIn('http_headers', driver.params({**REQ, 'ua': 'default'}))
        # anything but "default" is the honest UA
        self.assertEqual(driver.params({**REQ, 'ua': ''})['http_headers'], {'User-Agent': driver.HONEST_UA})

    def test_locate_selector_keeps_other_entries(self):
        sel = driver.params({**REQ, 'fmt': 'hd'})['format']
        self.assertEqual(sel({'formats': [{'format_id': 'sd'}, {'format_id': 'hd'}]}), [{'format_id': 'hd'}])
        self.assertEqual(sel({'formats': [{'format_id': 'sd'}]}), [{'format_id': 'sd'}])
        self.assertEqual(sel({'formats': []}), [])

    def test_only_allowed_extractors_load(self):
        with yt_dlp.YoutubeDL(driver.params({**REQ, 'extractors': ['generic']})) as y:
            self.assertEqual(set(y._ies), {'Generic'})
        with yt_dlp.YoutubeDL(driver.params({**REQ, 'extractors': []})) as y:
            self.assertEqual(y._ies, {})
        # a dot in a name is a dot, not "any character" (ruling R8)
        self.assertEqual(driver.params({**REQ, 'extractors': ['vm.examplevideo']})['allowed_extractors'],
                         [r'vm\.examplevideo'])
        with yt_dlp.YoutubeDL(driver.params({**REQ, 'extractors': ['generi.']})) as y:
            self.assertEqual(y._ies, {})

    def test_classify(self):
        cases = [
            (wrapped(UnsupportedError('https://example.org/x')), ('unsupported', 0)),
            (wrapped(GeoRestrictedError('blocked')), ('geo', 0)),
            (wrapped(http(429)), ('rate_limited', 429)),
            (wrapped(http(401)), ('refused', 401)),
            (wrapped(http(403)), ('refused', 403)),
            (wrapped(http(404)), ('unavailable', 404)),
            (wrapped(http(410)), ('unavailable', 410)),
            # a platform 5xx is an outage, not a removed post
            (wrapped(http(500), 'x'), ('network', 500)),
            (wrapped(http(503), 'Unable to download webpage: HTTP Error 503: Service Unavailable'), ('network', 503)),
            # an unmapped 4xx leaves the extractor's own text to the markers
            (wrapped(http(400), 'Sign in to confirm you are not a bot'), ('login', 400)),
            (wrapped(TransportError(cause=TimeoutError())), ('timeout', 0)),
            (wrapped(TransportError(cause=ConnectionResetError())), ('network', 0)),
            (wrapped(ProxyError(cause=OSError())), ('network', 0)),
            (text('Unsupported URL: https://example.org/x'), ('unsupported', 0)),
            (DownloadError('ERROR: No suitable extractor found for URL x'), ('unsupported', 0)),
            (text('Rate limit exceeded'), ('rate_limited', 0)),
            (text('only available for registered users'), ('login', 0)),
            (text('Sign in to confirm'), ('login', 0)),
            (text('Video unavailable'), ('unavailable', 0)),
            (text('This post does not exist'), ('unavailable', 0)),
            (text('No video could be found in this post'), ('unsupported', 0)),
            (text('Requested format is not available. Use --list-formats for a list of available formats'),
             ('no_format', 0)),
            (text('An extractor error has occurred. (caused by KeyError)'), ('broken', 0)),
            # types before texts
            (wrapped(http(429), 'This video is private'), ('rate_limited', 429)),
            (wrapped(http(403), 'This video is private'), ('refused', 403)),
            # texts in contract order
            (text('login: rate limit'), ('rate_limited', 0)),
        ]
        for exc, want in cases:
            with self.subTest(exc=str(exc)):
                self.assertEqual(driver.classify(exc)[:2], want)
        self.assertEqual(driver.classify(KeyError('x')), ('broken', 0, 'KeyError', ''))
        self.assertEqual(driver.classify(wrapped(TransportError(cause=TimeoutError())))[2], 'TimeoutError')
        self.assertEqual(driver.classify(wrapped(http(404)))[2], 'HTTPError')

    def test_unsupported_reason(self):
        # which rule made the call unsupported; '' for every other class
        cases = [
            (wrapped(UnsupportedError('https://example.org/x')), 'no_extractor'),
            (text('Unsupported URL: https://example.org/x'), 'no_extractor'),
            (DownloadError('ERROR: No suitable extractor found for URL x'), 'no_extractor'),
            (text('No video could be found in this post'), 'no_video'),
            (text('No video formats found!'), 'no_video'),
            (text('This is not a video'), 'no_video'),
            (text('Video unavailable'), ''),
            (wrapped(http(404)), ''),
            (text('An extractor error has occurred. (caused by KeyError)'), ''),
        ]
        for exc, want in cases:
            with self.subTest(exc=str(exc)):
                self.assertEqual(driver.classify(exc)[3], want)

    def test_entry(self):
        info = {'id': 'abc123', 'display_id': 'abc123', 'channel_id': None, 'uploader_id': 42,
                'webpage_url': 'https://video.example.org/p/abc123', 'title': 't' * 600, 'description': 'd' * 400,
                'duration': 12.7, 'format_id': 'hd', 'url': 'https://cdn.example.net/v.mp4', 'ext': 'mp4',
                'protocol': 'https', 'http_headers': {'User-Agent': driver.HONEST_UA, 'X-A': '1'},
                'thumbnail': 'https://img.example.net/t.jpg'}
        e = driver.entry(info, FakeYDL(None))
        self.assertEqual(e['thumbnail'], 'https://img.example.net/t.jpg')
        self.assertEqual(e['channel_id'], '')
        self.assertEqual(e['id'], 'abc123')
        self.assertEqual(e['uploader_id'], '42')
        self.assertEqual(e['duration'], 12)
        self.assertEqual(len(e['title']), 512)
        self.assertEqual(len(e['description']), 300)
        self.assertEqual(e['headers'], {'User-Agent': driver.HONEST_UA, 'X-A': '1'})
        self.assertEqual(e['cookie'], 'sid=1')
        bare = driver.entry({'duration': None}, FakeYDL(None))
        self.assertEqual((bare['duration'], bare['url'], bare['cookie'], bare['thumbnail']), (0, '', '', ''))

    def test_none_is_unsupported(self):
        with fake(None):
            self.assertEqual(driver.extract(REQ), {'class': 'unsupported', 'status': 0, 'exc': '', 'reason': 'no_result'})

    def test_engine_reasons(self):
        # The engine itself, offline: an extractor of the address that finds
        # no video in the post returns nothing, or a video without formats.
        cases = [
            (None, {'class': 'unsupported', 'status': 0, 'exc': '', 'reason': 'no_result'}),
            ({'id': '1', 'title': 't', 'formats': []},
             {'class': 'unsupported', 'status': 0, 'exc': 'ExtractorError', 'reason': 'no_video'}),
        ]
        for result, want in cases:
            with self.subTest(result=result), engine_with(result):
                self.assertEqual(quiet_extract(REQ), want)
        with engine_with({'id': '1', 'title': 't', 'url': 'https://cdn.example.net/v.mp4', 'ext': 'mp4'}):
            self.assertEqual(quiet_extract(REQ)['entries'][0]['url'], 'https://cdn.example.net/v.mp4')

    def test_gone_marker(self):
        # The post's page holds a gone marker of the rule: the post is not
        # there, when the extractor made nothing of the page.
        gone = {**REQ, 'gone': ['>Not found<']}
        missing = '<p class="err">Not found</p>'
        video = {'id': '1', 'title': 't', 'url': 'https://cdn.example.net/v.mp4', 'ext': 'mp4'}
        unavailable = {'class': 'unavailable', 'status': 0, 'exc': '', 'reason': ''}
        cases = [
            (gone, missing, None, unavailable),
            (gone, missing, ExtractorError('Unable to extract video'), {**unavailable, 'exc': 'ExtractorError'}),
            (gone, missing, ExtractorError('No video could be found in this post', expected=True),
             {**unavailable, 'exc': 'ExtractorError'}),
            # no marker on the page, or none in the rule: as before
            (gone, '<div>Not found in this post</div>', None,
             {'class': 'unsupported', 'status': 0, 'exc': '', 'reason': 'no_result'}),
            (REQ, missing, None, {'class': 'unsupported', 'status': 0, 'exc': '', 'reason': 'no_result'}),
            (REQ, missing, ExtractorError('Unable to extract video'),
             {'class': 'broken', 'status': 0, 'exc': 'ExtractorError', 'reason': ''}),
        ]
        for req, page, result, want in cases:
            with self.subTest(req=req.get('gone'), page=page, result=result), engine_page(page, result):
                self.assertEqual(quiet_extract(req), want)
        # a clip the extractor found stands, marker or not
        with engine_page(missing, video):
            self.assertEqual(quiet_extract(gone)['entries'][0]['url'], 'https://cdn.example.net/v.mp4')
        # the engine's reading is its own again after the call
        self.assertEqual(driver.InfoExtractor._webpage_read_content.__qualname__, 'InfoExtractor._webpage_read_content')

    def test_gone_marker_keeps_other_classes(self):
        # A marker on the post's page turns only "the extractor made nothing
        # of it" into unavailable: a throttle, a refusal, a network failure
        # and the rest are the platform's own word and reach the breaker.
        gone = {**REQ, 'gone': ['>Not found<']}
        missing = '<p class="err">Not found</p>'
        cases = [
            ('rate_limited', ExtractorError('Unable to download webpage', cause=http(429))),
            ('refused', ExtractorError('Unable to download webpage', cause=http(403))),
            ('network', ExtractorError('Unable to download webpage', cause=http(503))),
            ('network', ExtractorError('Unable to download webpage', cause=TransportError(cause=ConnectionResetError()))),
            ('timeout', ExtractorError('Unable to download webpage', cause=TransportError(cause=TimeoutError()))),
            ('geo', GeoRestrictedError('blocked')),
            ('login', ExtractorError('This post is only available for registered users', expected=True)),
            # the engine's own: no format of the selector
            ('no_format', {'id': '1', 'title': 't', 'formats': [
                {'format_id': 'a', 'url': 'https://cdn.example.net/v.flv', 'ext': 'flv', 'protocol': 'https'}]}),
        ]
        for cls, result in cases:
            with self.subTest(cls=cls, result=str(result)):
                with engine_page(missing, result):
                    plain = quiet_extract(REQ)
                with engine_page(missing, result):
                    marked = quiet_extract(gone)
                self.assertEqual(plain['class'], cls)
                self.assertEqual(marked, plain)

    def test_gone_marker_post_page_only(self):
        # Only the post's own page counts: not a page it links to, not a
        # preview elsewhere, not where a redirect took the read.
        gone = {**REQ, 'gone': ['>Not found<']}
        missing = '<p class="err">Not found</p>'
        plain = '<div>a post</div>'
        no_result = {'class': 'unsupported', 'status': 0, 'exc': '', 'reason': 'no_result'}
        unavailable = {'class': 'unavailable', 'status': 0, 'exc': '', 'reason': ''}
        cases = [
            ('a second, linked page', [(POST_PAGE, plain), ('https://video.example.org/p/2', missing)], no_result),
            ('a preview on another host', [(POST_PAGE, plain), ('https://preview.example.net/p/1', missing)], no_result),
            ('a redirect elsewhere', [('https://video.example.org/', missing)], no_result),
            # the post's page read after another one still counts
            ('the post after a linked page', [('https://video.example.org/api', '{}'), (POST_PAGE, missing)], unavailable),
            ('the post over http', [('http://VIDEO.example.org/p/1', missing)], unavailable),
        ]
        for name, reads, want in cases:
            with self.subTest(name), engine_page(None, None, reads):
                self.assertEqual(quiet_extract(gone), want)

    def test_set(self):
        info = {'_type': 'playlist', 'entries': [{'id': 'e1'}, None, {'id': 'e2'}]}
        with fake(info):
            r = driver.extract(REQ)
        self.assertTrue(r['set'])
        self.assertEqual([e['id'] for e in r['entries']], ['e1', 'e2'])

    def test_no_extractor_is_unsupported(self):
        # an address no extractor of the rule fits, such as a channel's page
        # under a rule of posts
        r = quiet_extract({**REQ, 'url': 'https://example.org/x', 'extractors': []})
        self.assertEqual((r['class'], r['reason']), ('unsupported', 'no_extractor'))
        with engine_with(None):
            r = quiet_extract({**REQ, 'url': 'https://video.example.org/channel'})
        self.assertEqual((r['class'], r['reason']), ('unsupported', 'no_extractor'))

    def test_proxy_refusal_is_network(self):
        r = quiet_extract({**REQ, 'url': 'https://example.org/x', 'extractors': ['generic'],
                           'proxy': 'http://127.0.0.1:%d' % closed_port()})
        self.assertEqual(r['class'], 'network')

    def test_main_stdout_is_one_line(self):
        with fake({'id': 'abc123', 'url': 'https://cdn.example.net/v.mp4'}, noise=True):
            out, err = run_main(json.dumps(REQ))
        self.assertEqual(out.count('\n'), 1)
        self.assertTrue(out.endswith('\n'))
        self.assertNotIn('noise', out)
        self.assertIn('noise', err)
        self.assertEqual(json.loads(out)['entries'][0]['id'], 'abc123')

    def test_version_and_extractors(self):
        v = json.loads(run_main('{"op": "version"}')[0])
        self.assertEqual(v['version'], yt_dlp.version.__version__)
        self.assertIsInstance(v['ca'], int)
        names = json.loads(run_main('{"op": "extractors"}')[0])['extractors']
        self.assertIn('generic', names)
        self.assertTrue(all(n == n.lower() for n in names))

    def test_script_caps_memory(self):
        # ruling R27: as a script the driver caps its address space
        with mock.patch('resource.setrlimit') as setrlimit, \
                mock.patch.object(sys, 'stdin', io.StringIO('{"op": "version"}')), \
                mock.patch.object(sys, 'stdout', io.StringIO()), self.assertRaises(SystemExit):
            runpy.run_path(driver.__file__, run_name='__main__')
        setrlimit.assert_called_once_with(resource.RLIMIT_AS, (512 << 20, 512 << 20))

    def test_bad_input_is_broken(self):
        self.assertEqual(json.loads(run_main('not json')[0])['class'], 'broken')
        # no proxy: the engine would dial past the address filter
        r = json.loads(run_main(json.dumps({**REQ, 'extractors': [], 'proxy': ''}))[0])
        self.assertEqual((r['class'], r['exc']), ('broken', 'ValueError'))


if __name__ == '__main__':
    unittest.main()
