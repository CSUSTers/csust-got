# Pastebin

把文本或文件上传到 ipfS3 Pastebin（https://ipfs3-pastebin.pages.dev/ ）并得到公开链接。用户要求“贴出来”“传到 pastebin”“给个链接”时使用。

**贴上去的内容对所有人公开，而且删不掉**：内容进入公共 IPFS 网络，没有删除办法，拿到链接的人都能看。

## 上传前

- 只上传用户明确要求贴的内容。回答太长不是上传的理由，按平时的方式提交答案即可。
- 不上传密码、token、密钥、Cookie、内网地址、配置文件原文，也不上传他人的个人信息、群聊记录或群内图片。内容里混有这些时，先去掉再贴，并告诉用户去掉了什么；去不掉就不贴。
- 用户要贴的内容看起来是私密的，先说明“公开且删不掉”，等用户确认再传。
- 不为测试上传。确认内容无误后只传一次，改一个字就会产生一个新链接，旧链接仍然有效。

## 上传

先把内容写成 `/workspace` 下的文件（已有文件则跳过这一步），再运行下面的命令。只改 `f` 和 `type`：

```bash
cat > /workspace/paste.md <<'PASTE_END'
要贴的内容
PASTE_END
```

```bash
f=/workspace/paste.md
type='text/plain;charset=utf-8'
name=$(basename "$f")
url="https://ipfs3.moyuteam.me/pastebin/pastebin/$(openssl rand -hex 16)/$name"
head=$(fetch PUT "$url" "Content-Type:$type" --raw "@$f" --headers --check-status 2>&1); code=$?
cid=$(printf '%s\n' "$head" | tr -d '\r"' | sed -n 's/^x-amz-meta-ipfs-cid: *//Ip' | head -n 1)
if [ "$code" -eq 0 ] && [ -n "$cid" ]; then
  echo "https://apac.orbitor.dev/ipfs/$cid?filename=$name"
else
  printf 'upload failed (exit %s)\n%s\n' "$code" "$head"
fi
```

- 文件名只用英文字母、数字、`.`、`-`、`_`，并带正确的扩展名（`.txt`、`.md`、`.json`、`.png` 等），浏览器靠它决定怎么显示。
- 文本和代码的 `type` 用 `text/plain;charset=utf-8`；图片用 `image/png` 等；其他文件用 `application/octet-stream`。
- 单个文件上限 8 MiB，更大的文件不要拆开传，告诉用户超限。
- 不需要登录或密钥。不支持 ZIP 解包和网页上的加密功能，需要这些时让用户自己打开网站操作。

## 回答用户

- 给出命令打印的链接，并说明它是公开的、删不掉。不要自己拼写或猜测链接。
- 命令没有打印链接就是没有成功，不得声称已上传。
- HTTP 403、429、507 或 5xx：说明原因，最多重试一次。超时（exit 28）时内容可能已经存上，只是没拿到链接，重试会再存一份。
- 命令打印了链接就是上传成功，不用再打开核对：沙箱里的 `fetch` 连不上这个链接的域名，报错不代表上传失败。
