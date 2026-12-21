"""Compile the existing skeleton's constant replies and dynamic record templates."""
import ast
import json
from pathlib import Path
import re
from generate_v2 import business, generate

ROOT = Path(__file__).resolve().parents[1] / 'simple'


def generate_skeleton(lang):
    if lang == 'c':
        src = (ROOT / 'c/src/plugin.c').read_text()
        records = {key: ast.literal_eval('(' + value + ')') for key, value in
                   re.findall(r'static const char\* (\w+)_RESPONSE =\s*(.*?);\n', src, re.S)}
    else:
        src = (ROOT / 'rust/src/legacy.rs').read_text()
        records = dict(re.findall(r'const (\w+)_RESPONSE: &str = r#"(.*?)"#;', src))
    static = {
        'REGISTRATION': ['plugin.register', 'plugin.reconfigure'],
        'MODEL': ['model.register', 'model.static', 'model.for_auth'],
        'IDENTIFIER': ['auth.identifier', 'frontend_auth.identifier', 'executor.identifier', 'thinking.identifier'],
        'LOGIN_START': ['auth.login.start'], 'LOGIN_POLL': ['auth.login.poll'],
        'FRONTEND_AUTH': ['frontend_auth.authenticate'], 'STREAM': ['executor.execute_stream'],
        'CLI_REGISTER': ['command_line.register'], 'CLI_EXECUTE': ['command_line.execute'],
        'MANAGEMENT_REGISTER': ['management.register'],
    }
    cases = {}
    for key, methods in static.items():
        data = business(json.loads(records[key])['result'])
        if 'Resources' in data:
            data['resources'] = data.pop('Resources')
        for method in methods:
            cases[method] = data
    pid = 'plugin-example-' + lang
    auth = dict(Provider=pid, ID=pid, FileName=pid + '.json', Label='Plugin Example ' + lang.title(),
                StorageJSON=b'', Metadata={'type': pid})
    cases['auth.parse'] = dict(Handled=True, Auth=auth)
    cases['auth.refresh'] = dict(Auth=auth)
    headers = {'content-type': ['application/json']}
    cases['executor.execute'] = cases['executor.count_tokens'] = dict(Payload=b'', Headers=headers)
    cases['executor.http_request'] = cases['management.handle'] = dict(Body=b'', StatusCode=200, Headers=headers)
    cases['thinking.apply'] = dict(Body=b'')
    cases['usage.handle'] = dict(Count=0)
    for method in ('request.translate', 'request.normalize', 'response.translate', 'response.normalize_before', 'response.normalize_after'):
        cases[method] = None
    generate(ROOT, lang, cases, dynamic=(9, 12, 24, 26, 27, 28, 29, 35, 36, 37, 45, 46, 50))


if __name__ == '__main__':
    for language in ('c', 'rust'):
        generate_skeleton(language)
