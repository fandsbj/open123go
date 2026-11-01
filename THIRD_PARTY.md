# 第三方组件与许可声明

本仓库（open123go 社区版）源码整体以双许可发布（见 [LICENSE](LICENSE)）。
以下为随源码分发的**第三方组件**，它们保留各自原始许可与版权，不属于本仓库双许可覆盖范围：

| 组件 | 文件 | 许可 | 版权 | 来源 |
|---|---|---|---|---|
| xterm.js | `web/xterm.js`（minified 发行版） | MIT | Copyright (c) 2014 The xterm.js authors | https://github.com/xtermjs/xterm.js |
| xterm.js fit addon | `web/xterm-fit.js`（minified 发行版） | MIT | Copyright (c) 2014 The xterm.js authors | https://github.com/xtermjs/xterm.js/tree/master/addons/addon-fit |
| xterm.css | `web/xterm.css` | MIT | Copyright (c) 2014 The xterm.js authors；内含 Christopher Jeffrey 部分代码 | 同上 |

## MIT 许可证文本

```
MIT License

Copyright (c) 2014 The xterm.js authors. All rights reserved.

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in
all copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
THE SOFTWARE.
```

> 说明：`web/xterm.js` 与 `web/xterm-fit.js` 为 minified 发行文件，其原厂发行包的版权
> 头在构建产物中未内联——按 MIT 要求，本文件作为保留版权与许可声明的载体。
> 第三方依赖的 Go module（见 `go.mod`）由 Go 工具链按各自 LICENSE 随构建分发，不随源码入库。
