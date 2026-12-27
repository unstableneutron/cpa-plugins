# Third-Party Notices

## Upstream inspiration

The behavior of this native plugin is inspired by
[`wellmade-play/deepseek-jailbreak-proxy`](https://github.com/wellmade-play/deepseek-jailbreak-proxy)
through revision `338ba0b1669eff9cdf5345ea729bcee92e9c0803`, and was
independently implemented in Go after static reading of that project.

That revision has **no published license**: there is no `LICENSE`, `LICENSE.md`
or other license file in the repository tree, and no license grant in its
README. Accordingly, no upstream source code, system prompt, prompt file, probe
list, configuration file or other prose is bundled with this plugin or its
archive. The default system, retry, reinject, prefill, judge and rewrite
prompts were written for this repository, and operators can replace each of
them through configuration.

## Go standard library

The plugin links the Go standard library. Its copyright and permission notice
is included in the archive as `GO_NOTICES.txt`.

## gopkg.in/yaml.v3 v3.0.1

The plugin uses `gopkg.in/yaml.v3` for configuration parsing. That project is
covered by two licenses: MIT for files ported from libyaml, and Apache 2.0 for
the remaining files.

#### MIT License

The following files were ported to Go from C files of libyaml, and thus are
still covered by their original MIT license, with the additional copyright
starting in 2011 when the project was ported over:

    apic.go emitterc.go parserc.go readerc.go scannerc.go
    writerc.go yamlh.go yamlprivateh.go

Copyright (c) 2006-2010 Kirill Simonov
Copyright (c) 2006-2011 Kirill Simonov

Permission is hereby granted, free of charge, to any person obtaining a copy of
this software and associated documentation files (the "Software"), to deal in
the Software without restriction, including without limitation the rights to
use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies
of the Software, and to permit persons to whom the Software is furnished to do
so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.

#### Apache License 2.0

All the remaining project files are covered by the Apache license:

Copyright (c) 2011-2019 Canonical Ltd

Licensed under the Apache License, Version 2.0 (the "License"); you may not use
this file except in compliance with the License. You may obtain a copy of the
License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software distributed
under the License is distributed on an "AS IS" BASIS, WITHOUT WARRANTIES OR
CONDITIONS OF ANY KIND, either express or implied. See the License for the
specific language governing permissions and limitations under the License.
