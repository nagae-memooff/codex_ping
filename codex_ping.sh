#!/bin/bash -e
LOG_FILE="/root/codex_ping/codex_ping.log"
LAST_OUTPUT=`tail -44 $LOG_FILE`

PROMPT="
告诉我三个服务端开发相关的豆知识、以及三个客户端(pc/android/ios)原生开发的豆知识。每一个200字到400字以内。但不要和下面列出的重复：

${LAST_OUTPUT}
"

date >> $LOG_FILE
# docker run --rm --security-opt seccomp=unconfined codex-ping >> $LOG_FILE


docker run --rm -v /root/codex_ping/codex:/root/.codex --security-opt seccomp=unconfined codex-ping bash -l -c "codex -c 'model = \"gpt-5.5\"' -c 'model_reasoning_effort = \"high\"' exec --skip-git-repo-check '${PROMPT}'" >> $LOG_FILE
docker run --rm -v /root/codex_ping/codex:/root/.codex --security-opt seccomp=unconfined codex-ping bash -l -c "codex -c 'model = \"gpt-5.5\"' -c 'model_reasoning_effort = \"high\"' exec --skip-git-repo-check '${PROMPT}'" >> $LOG_FILE
docker run --rm -v /root/codex_ping/codex:/root/.codex --security-opt seccomp=unconfined codex-ping bash -l -c "codex -c 'model = \"gpt-5.5\"' -c 'model_reasoning_effort = \"high\"' exec --skip-git-repo-check '${PROMPT}'" >> $LOG_FILE
