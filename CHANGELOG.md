# Changelog

All notable changes to this project will be documented in this file.

The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [0.1.43](https://github.com/attune-io/attune/compare/v0.1.42...v0.1.43) (2026-12-29)


### Features

* shrink leftover envelope slack and refuse deferred preemption ([#1253](https://github.com/attune-io/attune/issues/1253)) ([ac3d681](https://github.com/attune-io/attune/commit/ac3d68121420869e64363cfb5010f349a00efb96))


### Bug Fixes

* keep deferred revert envelopes on the saved pre-raise value ([#1255](https://github.com/attune-io/attune/issues/1255)) ([f272f67](https://github.com/attune-io/attune/commit/f272f674c39fa5da7315d0930102ba9c855b0d7d))
* keep preemption refunds, cooldown, and inherited revert matches ([#1256](https://github.com/attune-io/attune/issues/1256)) ([b487b31](https://github.com/attune-io/attune/commit/b487b3186f3081bf746092c85172fde3efb3bab2))
* keep windows tool paths in make recipes ([#1259](https://github.com/attune-io/attune/issues/1259)) ([2f376a1](https://github.com/attune-io/attune/commit/2f376a1aca2831ba9d91fb605c13a9a535602fcc))

## [0.1.42](https://github.com/attune-io/attune/compare/v0.1.41...v0.1.42) (2026-12-16)


### Bug Fixes

* close quota, scrape, and ci review findings ([#1228](https://github.com/attune-io/attune/issues/1228)) ([e995045](https://github.com/attune-io/attune/commit/e995045cdbcab638f0ae49573017f9a93dd67037))
* correct envelope revert, notready time, rate clamp, and explain ([#1235](https://github.com/attune-io/attune/issues/1235)) ([548483e](https://github.com/attune-io/attune/commit/548483ecb2b3b36a9da334071c6f2abcf3a6626f)), closes [#1230](https://github.com/attune-io/attune/issues/1230) [#1231](https://github.com/attune-io/attune/issues/1231) [#1232](https://github.com/attune-io/attune/issues/1232) [#1233](https://github.com/attune-io/attune/issues/1233)
* keep the recorded canary pods across reconciles ([#1236](https://github.com/attune-io/attune/issues/1236)) ([fe3bf88](https://github.com/attune-io/attune/commit/fe3bf8870609655beff1d7252ba6051ddcbad1af))
* restore requests-only reverts and reject bare limit multipliers ([#1234](https://github.com/attune-io/attune/issues/1234)) ([3aad7a1](https://github.com/attune-io/attune/commit/3aad7a1816ee072fcf93aab0c1daaa9e80afe6ca))

## [0.1.41](https://github.com/attune-io/attune/compare/v0.1.40...v0.1.41) (2026-12-10)


### Bug Fixes

* match quota scopes and refund the recorded charge ([#1206](https://github.com/attune-io/attune/issues/1206)) ([b534f30](https://github.com/attune-io/attune/commit/b534f30df3acd8c2bd26299a14e23aa2d8a5bc06))
* read attune defaults from the api server ([#1207](https://github.com/attune-io/attune/issues/1207)) ([4cb294f](https://github.com/attune-io/attune/commit/4cb294fa70caac4f873a9eccf1a3deeca225bf8c))
* restore lower memory limits on revert for kubernetes 1.34+ ([#1204](https://github.com/attune-io/attune/issues/1204)) ([714f76a](https://github.com/attune-io/attune/commit/714f76a81b62d3d2718237a4387703a3075698c3))

## [0.1.40](https://github.com/attune-io/attune/compare/v0.1.39...v0.1.40) (2026-11-25)


### Bug Fixes

* authenticate operator metrics and harden the default install ([#1191](https://github.com/attune-io/attune/issues/1191)) ([086dd48](https://github.com/attune-io/attune/commit/086dd48eba555476791be79f7c23debc5f50be8a))
* bump cel-go to v0.30.0 ([#1193](https://github.com/attune-io/attune/issues/1193)) ([a497c1c](https://github.com/attune-io/attune/commit/a497c1cacfb6e3c82e75683dd1f1b6f636f3ab86))
* hold the eviction lock through release and pin the chart image scan ([#1182](https://github.com/attune-io/attune/issues/1182)) ([3e4ff22](https://github.com/attune-io/attune/commit/3e4ff22a1ee7cf7a3b0fec775292fc15f3a9c948))
* keep the chart image tag on the released appVersion ([#1192](https://github.com/attune-io/attune/issues/1192)) ([4c3a86c](https://github.com/attune-io/attune/commit/4c3a86c5dca55f0dcfe0a9c5c59b7387f40d0e95))
* republish chart annotations off the latest image tag ([#1184](https://github.com/attune-io/attune/issues/1184)) ([01d8289](https://github.com/attune-io/attune/commit/01d828913e96f1efa5409f3da70426e280cd7612))

## [0.1.39](https://github.com/attune-io/attune/compare/v0.1.38...v0.1.39) (2026-11-20)


### Bug Fixes

* count sidecars declared before an init in the pod envelope ([#1172](https://github.com/attune-io/attune/issues/1172)) ([0382ab8](https://github.com/attune-io/attune/commit/0382ab818f085162420e030b828faa292807cc68))
* name the namespace when export list cannot find it ([#1175](https://github.com/attune-io/attune/issues/1175)) ([0f318c1](https://github.com/attune-io/attune/commit/0f318c17e5429cf5db82ef34a64377d6a33eaaac))

## [0.1.38](https://github.com/attune-io/attune/compare/v0.1.37...v0.1.38) (2026-11-18)


### Bug Fixes

* alert when the operator stops reporting metrics ([#1142](https://github.com/attune-io/attune/issues/1142)) ([2d39951](https://github.com/attune-io/attune/commit/2d3995193aeca16fcb9e3bb576e083e70035ed76))
* confirm committed reverts and correct the recommend schedule warning ([#1163](https://github.com/attune-io/attune/issues/1163)) ([18f7bd4](https://github.com/attune-io/attune/commit/18f7bd4f00ada2745e102554ecec7ccce235f426))
* correct low-severity resize, gitops, and ci defects ([#1162](https://github.com/attune-io/attune/issues/1162)) ([4856f19](https://github.com/attune-io/attune/commit/4856f194eb550e2bc94dc032c68bc7bb0e124c4e))
* count effective pod requests in the node-capacity pre-check ([#1169](https://github.com/attune-io/attune/issues/1169)) ([f16d29c](https://github.com/attune-io/attune/commit/f16d29c9e56dbf476c10dc4127efc302d9e140cb))
* do not expire a startup boost while the namespace is frozen ([#1164](https://github.com/attune-io/attune/issues/1164)) ([694393f](https://github.com/attune-io/attune/commit/694393f8f441834a2e0c77c09626f90a1b342a26))
* keep cooldown keys and export labels within Kubernetes length limits ([#1144](https://github.com/attune-io/attune/issues/1144)) ([e544431](https://github.com/attune-io/attune/commit/e5444319c6304797059aa745b718fc2eadb67f9e))
* name the live pod uid in the replacement error ([#1165](https://github.com/attune-io/attune/issues/1165)) ([23dea06](https://github.com/attune-io/attune/commit/23dea06b6200ad9bc47307ddbf8328c5abb87c55))
* publish the helm chart overview on docker hub ([#1128](https://github.com/attune-io/attune/issues/1128)) ([1047e60](https://github.com/attune-io/attune/commit/1047e606e38023e094aed8f95758ef6e367d9680))
* read the fleet report ConfigMap without the namespace-scoped cache ([#1143](https://github.com/attune-io/attune/issues/1143)) ([26c11b3](https://github.com/attune-io/attune/commit/26c11b35fcd82dd407faedd094f489c2e630a441))
* restart an app's canary watch after a late revert ([#1168](https://github.com/attune-io/attune/issues/1168)) ([42aefeb](https://github.com/attune-io/attune/commit/42aefeb1dad7ad4fc7a831e2758c5784d9d6faa6)), closes [#1166](https://github.com/attune-io/attune/issues/1166)

## [0.1.37](https://github.com/attune-io/attune/compare/v0.1.36...v0.1.37) (2026-11-08)


### Bug Fixes

* check out bounded-run.sh for the image mirror ([#1112](https://github.com/attune-io/attune/issues/1112)) ([647c8a0](https://github.com/attune-io/attune/commit/647c8a0e2d66e775cbf79ae41f4f22ff5357ef04))
* cut errors on characters and bound wedged docker commands ([#1110](https://github.com/attune-io/attune/issues/1110)) ([d778e3f](https://github.com/attune-io/attune/commit/d778e3f1d961de39e408e538e37e5d2c8bfdd8b7))
* finish pod claim, manual Job sizing, and command bounds ([#1124](https://github.com/attune-io/attune/issues/1124)) ([c83ba98](https://github.com/attune-io/attune/commit/c83ba982b838b6034221d9b31f9411c6d7f3d1ca))
* keep manual Jobs and bound wedged commands ([#1122](https://github.com/attune-io/attune/issues/1122)) ([65c61cb](https://github.com/attune-io/attune/commit/65c61cbe83384f88376041d1299a81ab9ee32892))
* let a CronJob keep the pod its Job owns ([#1123](https://github.com/attune-io/attune/issues/1123)) ([cc26bc8](https://github.com/attune-io/attune/commit/cc26bc83bfd11ca7a4fed35c3918693dd09efdee))
* skip Jobs a CronJob already owns ([#1113](https://github.com/attune-io/attune/issues/1113)) ([f170d71](https://github.com/attune-io/attune/commit/f170d71f4e74044d05f6eced157947b06a69c9dd))

## [0.1.36](https://github.com/attune-io/attune/compare/v0.1.35...v0.1.36) (2026-11-07)


### Bug Fixes

* build with go 1.27.3 for cve-2026-111943 ([#1067](https://github.com/attune-io/attune/issues/1067)) ([b680b0b](https://github.com/attune-io/attune/commit/b680b0b244210dd68dce588d388acd225145cba2))
* bump golang.org/x/net to 0.62.0 ([#1076](https://github.com/attune-io/attune/issues/1076)) ([c4c30b3](https://github.com/attune-io/attune/commit/c4c30b38dd5da4e0f32f1f53cd6fca40e6f78e2c))
* bump k8s client libraries to v0.37.2 ([#1082](https://github.com/attune-io/attune/issues/1082)) ([d4830ae](https://github.com/attune-io/attune/commit/d4830ae99458ca6be29b046c666970d1ff2d5df3)), closes [#1079](https://github.com/attune-io/attune/issues/1079)
* cap workload errors and show inherited export ([#1091](https://github.com/attune-io/attune/issues/1091)) ([8c71737](https://github.com/attune-io/attune/commit/8c71737da0eeff0a9ba52b26c7a087837d35aac2))
* correct savings scope and the rate window floor ([#1078](https://github.com/attune-io/attune/issues/1078)) ([2695cf0](https://github.com/attune-io/attune/commit/2695cf0a77e94d6a62142b0ca77f784611fcb29a))
* describe inherited ConfigMap export in the CLI ([#1092](https://github.com/attune-io/attune/issues/1092)) ([8515c95](https://github.com/attune-io/attune/commit/8515c95630346fb0838b008337aaee2089595130))
* hold template writes until the schedule window ([#1097](https://github.com/attune-io/attune/issues/1097)) ([785ad73](https://github.com/attune-io/attune/commit/785ad733473878860ac26d6a6cf84d6628d673d2))
* keep applied sizes and status rows across upgrade edges ([#1103](https://github.com/attune-io/attune/issues/1103)) ([4eca6f3](https://github.com/attune-io/attune/commit/4eca6f3bdcdd948e23fd3fc49700f4631473501b))
* keep each policy's savings gauges ([#1083](https://github.com/attune-io/attune/issues/1083)) ([a380bfa](https://github.com/attune-io/attune/commit/a380bfa5c1db72b6f38ffb4ec44e73026bb338b2))
* keep runtime profiles ahead of inherited defaults ([#1084](https://github.com/attune-io/attune/issues/1084)) ([f7eda35](https://github.com/attune-io/attune/commit/f7eda35f81b83205ebb46ef6caaa83787b51cb96))
* keep savings and explain honest for list failures and profiles ([#1090](https://github.com/attune-io/attune/issues/1090)) ([b7d0ee7](https://github.com/attune-io/attune/commit/b7d0ee727d40d63d2ed6ff00071ab16565a2690c))
* keep template limits when a later resize fails ([#1101](https://github.com/attune-io/attune/issues/1101)) ([1a6b631](https://github.com/attune-io/attune/commit/1a6b6311874a997134bf4a7f74ca266076263cc8))
* mark a failed safety rollback as Failed ([#1093](https://github.com/attune-io/attune/issues/1093)) ([f158764](https://github.com/attune-io/attune/commit/f15876429d1e696bf7807c82d305cc218d84e34c))
* reserve quota headroom before the next resize ([#1100](https://github.com/attune-io/attune/issues/1100)) ([c8c46ba](https://github.com/attune-io/attune/commit/c8c46baaa686b9b8f77af377167f0cb36e6807de))
* say workload changes are deferred outside the schedule ([#1098](https://github.com/attune-io/attune/issues/1098)) ([419e499](https://github.com/attune-io/attune/commit/419e49978dfdc25c15e18d27dbea7c4b70724d68))
* show ScheduleBlocked for days of week without windows ([#1099](https://github.com/attune-io/attune/issues/1099)) ([26aeaa6](https://github.com/attune-io/attune/commit/26aeaa681a38fb46a724593dacdd07516cfd32cb))
* sum savings across live pods and bump direct modules ([#1081](https://github.com/attune-io/attune/issues/1081)) ([e788e1a](https://github.com/attune-io/attune/commit/e788e1a4ca00a9dacade485ad9f6bab60dc2b13d))

## [0.1.35](https://github.com/attune-io/attune/compare/v0.1.34...v0.1.35) (2026-10-20)


### Features

* send a weekly rightsizing report ([#1056](https://github.com/attune-io/attune/issues/1056)) ([76be738](https://github.com/attune-io/attune/commit/76be7387b9ed0dae7c88ba6c9e452b24ce4db152))


### Bug Fixes

* harden the weekly rightsizing report ([#1058](https://github.com/attune-io/attune/issues/1058)) ([ca620df](https://github.com/attune-io/attune/commit/ca620dfeebe408c41bbd97a439fb6a7e9e108ff2))
* keep a no-policy week from paging the weekly report alert ([#1060](https://github.com/attune-io/attune/issues/1060)) ([14bfbe4](https://github.com/attune-io/attune/commit/14bfbe43b648d0a6f98708a8a8e1cb50feaa67d0))

## [0.1.34](https://github.com/attune-io/attune/compare/v0.1.33...v0.1.34) (2026-10-15)


### Bug Fixes

* install the pinned govulncheck binary ([#1045](https://github.com/attune-io/attune/issues/1045)) ([c3de5ce](https://github.com/attune-io/attune/commit/c3de5ce9eceeb92ac6266820e63fdb6df6f412fc))
* keep a grown hpa base when it has no container list ([#1053](https://github.com/attune-io/attune/issues/1053)) ([0fc1836](https://github.com/attune-io/attune/commit/0fc18362c29c05eb2c2f4b6aaa294a4709b99b05))
* keep prometheus samples when query infos are present ([#1043](https://github.com/attune-io/attune/issues/1043)) ([72fde3a](https://github.com/attune-io/attune/commit/72fde3ae354bc8497ed546099ee343439e62ac56))
* recompute hpa retune after a conflict ([#1052](https://github.com/attune-io/attune/issues/1052)) ([e97d778](https://github.com/attune-io/attune/commit/e97d77856bee00434ee207b71df7a91a8828076c)), closes [#1049](https://github.com/attune-io/attune/issues/1049)
* record the containers in an hpa resource base ([#1037](https://github.com/attune-io/attune/issues/1037)) ([cb432f7](https://github.com/attune-io/attune/commit/cb432f74cdc21f97271aa180d16651a2bf0962de))
* store the original hpa base when the percent does not change ([#1046](https://github.com/attune-io/attune/issues/1046)) ([44fba10](https://github.com/attune-io/attune/commit/44fba10be7d65b41fcbd6330be38705527e5dfbc))

## [0.1.33](https://github.com/attune-io/attune/compare/v0.1.32...v0.1.33) (2026-10-07)


### Features

* keep startup-boost samples out of the CPU percentile ([#898](https://github.com/attune-io/attune/issues/898)) ([060382a](https://github.com/attune-io/attune/commit/060382abf67b8b880975469b723e9f692c2e891f))
* per-container CPU and memory settings ([#904](https://github.com/attune-io/attune/issues/904)) ([13b1135](https://github.com/attune-io/attune/commit/13b113558f56dbb76d0c3fd54a42842254f95bfd))
* raise memory after an OOMKill on the original request ([#899](https://github.com/attune-io/attune/issues/899)) ([60ea11e](https://github.com/attune-io/attune/commit/60ea11e6cf0455a7dd82e4847ae2c15d53981832)), closes [#878](https://github.com/attune-io/attune/issues/878)
* retune memory HPA targets after a resize ([#903](https://github.com/attune-io/attune/issues/903)) ([6f74284](https://github.com/attune-io/attune/commit/6f74284ae4604e845cb6bee18e95c8497dce12c6))
* set a limit as a multiple of the request ([#897](https://github.com/attune-io/attune/issues/897)) ([8d4b95e](https://github.com/attune-io/attune/commit/8d4b95ef68635cc33c6fd8dea80f4102bc2d2a71))
* shorten the history window during a usage surge ([#901](https://github.com/attune-io/attune/issues/901)) ([a92a44e](https://github.com/attune-io/attune/commit/a92a44e099ec4a08e428ea0395e11f9d525b7a0e))
* sign Amazon Managed Prometheus queries with SigV4 ([#910](https://github.com/attune-io/attune/issues/910)) ([d86424f](https://github.com/attune-io/attune/commit/d86424fb8bd8f9898aea8c172bf43242c1ccea0f)), closes [#885](https://github.com/attune-io/attune/issues/885)
* target Argo Rollout workloads ([#909](https://github.com/attune-io/attune/issues/909)) ([f546698](https://github.com/attune-io/attune/commit/f546698c8544379324ce8aa9cf6db7c792befe5b))


### Bug Fixes

* allow memory limit decreases on kubernetes 1.34 ([#995](https://github.com/attune-io/attune/issues/995)) ([1d58821](https://github.com/attune-io/attune/commit/1d58821e5dc5ba315f5e64df4c3f719fd8b40e5a))
* assign the e2e nightly failure issue ([#1017](https://github.com/attune-io/attune/issues/1017)) ([214618d](https://github.com/attune-io/attune/commit/214618d8dcd27d3269ff7392567131088dff6eb5))
* confirm a timed-out resize and boost from the live pod ([#1015](https://github.com/attune-io/attune/issues/1015)) ([8b6ff18](https://github.com/attune-io/attune/commit/8b6ff1852dfd3b97a9e009bf689263822cbac11e))
* **controller:** expire only the containers startup boost raised ([#1024](https://github.com/attune-io/attune/issues/1024)) ([89e370c](https://github.com/attune-io/attune/commit/89e370cd333f092f0641c4518cde2da04df72d8f))
* copy inherited oomBump so built-ins do not rewrite defaults ([#911](https://github.com/attune-io/attune/issues/911)) ([4f08eb7](https://github.com/attune-io/attune/commit/4f08eb7ebc74aee1ad1ca37263a910d2d76ba64f)), closes [#902](https://github.com/attune-io/attune/issues/902)
* correct resize gates, oom floors, and policy defaults ([#990](https://github.com/attune-io/attune/issues/990)) ([9865ec6](https://github.com/attune-io/attune/commit/9865ec66a704d83f0a488d5b4ad6b68f8fc2de8b))
* count an OOM at maxAllowed once ([#1006](https://github.com/attune-io/attune/issues/1006)) ([fa7caf8](https://github.com/attune-io/attune/commit/fa7caf82d95f9ce57412fabd37312b65744cf0e4))
* count native sidecars and rollout templates ([#1020](https://github.com/attune-io/attune/issues/1020)) ([61b3e16](https://github.com/attune-io/attune/commit/61b3e1696806f4a92ebdddd64ad6c898c0d9afe1))
* count only this cycle's in-place resizes ([#890](https://github.com/attune-io/attune/issues/890)) ([8f5a7f8](https://github.com/attune-io/attune/commit/8f5a7f89ec2e9d909fb33a3b1de908ded7495ccf)), closes [#867](https://github.com/attune-io/attune/issues/867)
* drop Datadog null points instead of storing them as zero ([#887](https://github.com/attune-io/attune/issues/887)) ([d56861c](https://github.com/attune-io/attune/commit/d56861cb9a94d430bc6cb1cd29d3728e459c3496)), closes [#872](https://github.com/attune-io/attune/issues/872)
* drop unused apiservers list and rollouts watch ([#1010](https://github.com/attune-io/attune/issues/1010)) ([f3e5297](https://github.com/attune-io/attune/commit/f3e5297dd19fee8a7f413288036ce9fb39989668))
* evaluate SLO windows longer than the observation period ([#1005](https://github.com/attune-io/attune/issues/1005)) ([44bd6b9](https://github.com/attune-io/attune/commit/44bd6b9aa75158c34f3a1cb3d717c0a37992fcde))
* generate OperatorHub cluster rules from role.yaml ([#1009](https://github.com/attune-io/attune/issues/1009)) ([d598376](https://github.com/attune-io/attune/commit/d59837622998c422d579927838e76c8efc596587))
* keep a stored 0s on defaults through unrelated updates ([#988](https://github.com/attune-io/attune/issues/988)) ([b2022fa](https://github.com/attune-io/attune/commit/b2022fa422ae14d9b5b5e1205a86d298d7a8e2f5))
* keep capped startup series per container and admit unwatched policies ([#1032](https://github.com/attune-io/attune/issues/1032)) ([c3224c4](https://github.com/attune-io/attune/commit/c3224c44ec437d7c1b65c94248cbc81c5decfff5)), closes [#1026](https://github.com/attune-io/attune/issues/1026) [#1025](https://github.com/attune-io/attune/issues/1025)
* keep inherited defaults after a status write ([#1003](https://github.com/attune-io/attune/issues/1003)) ([1598817](https://github.com/attune-io/attune/commit/15988171ba158decd9be632501743c71c3107a7c))
* keep observation open after a held OOM revert ([#1008](https://github.com/attune-io/attune/issues/1008)) ([842d6ba](https://github.com/attune-io/attune/commit/842d6bae8be7a9158c7d6cd5a85af91fed8a2cbd))
* keep safety observation open until the kubelet applies the resize ([#1001](https://github.com/attune-io/attune/issues/1001)) ([625bf08](https://github.com/attune-io/attune/commit/625bf086e5eaa893ce1b08c47071c90151db726a))
* keep the go e2e suite inside one k3d node ([#922](https://github.com/attune-io/attune/issues/922)) ([55ed6b9](https://github.com/attune-io/attune/commit/55ed6b914491a6a22d67f7b1372b654e56c39c21)), closes [#921](https://github.com/attune-io/attune/issues/921)
* keep unchanged policies on the previous behavior ([#917](https://github.com/attune-io/attune/issues/917)) ([579b8ff](https://github.com/attune-io/attune/commit/579b8ffbb347d2dc1d4f7e7a6e05f55d555faee9))
* keep workloadref unread reason during template persistence ([#983](https://github.com/attune-io/attune/issues/983)) ([2c54905](https://github.com/attune-io/attune/commit/2c54905bd1e1958e86d7c8416f9f91b9a209d072))
* list defaults in policy admission only for a surge window ([#982](https://github.com/attune-io/attune/issues/982)) ([f01b936](https://github.com/attune-io/attune/commit/f01b93671767a058e2eead71834f4387ef4b416d))
* match CloudWatch Deployment and CronJob names ([#1019](https://github.com/attune-io/attune/issues/1019)) ([bac2c0e](https://github.com/attune-io/attune/commit/bac2c0e077f9d59a52d2bc0f18f57b71358d09c8)), closes [#958](https://github.com/attune-io/attune/issues/958)
* match cronjob pod names on the minute stamp ([#987](https://github.com/attune-io/attune/issues/987)) ([4ad8dbb](https://github.com/attune-io/attune/commit/4ad8dbbe1d9a4b1b53acdef236ee406e488ee0da))
* name a missing Attune CRD in kubectl attune doctor ([#1018](https://github.com/attune-io/attune/issues/1018)) ([bbb3bd6](https://github.com/attune-io/attune/commit/bbb3bd62c36c815b56c4bf448d7693ad2a9b8edd))
* persist a revert while tenant metrics stay rejected ([#1035](https://github.com/attune-io/attune/issues/1035)) ([6dffe34](https://github.com/attune-io/attune/commit/6dffe3485496fdb890a9fe7068bec9669e04fcfa))
* persist resize tracking with a merge patch ([#1002](https://github.com/attune-io/attune/issues/1002)) ([880458a](https://github.com/attune-io/attune/commit/880458aedf46e464f03eca177221f256ce637e5f))
* persist startup boost stamps with a merge patch ([#1014](https://github.com/attune-io/attune/issues/1014)) ([9fecf44](https://github.com/attune-io/attune/commit/9fecf4411a2811d744350d75f90d4190d7e409a4))
* recommend during a rollout and skip resize only while pods are replaced ([#895](https://github.com/attune-io/attune/issues/895)) ([76aaa79](https://github.com/attune-io/attune/commit/76aaa7930f5e3611c751a87d508df138bb7e53d0)), closes [#866](https://github.com/attune-io/attune/issues/866)
* reject a schedule window whose start equals its end ([#999](https://github.com/attune-io/attune/issues/999)) ([9dfab64](https://github.com/attune-io/attune/commit/9dfab64ebe59a74f60d30b03ed9ef4d4c99cb12e))
* reject a zero cooldown instead of stopping reconcile ([#888](https://github.com/attune-io/attune/issues/888)) ([cd1ce5d](https://github.com/attune-io/attune/commit/cd1ce5dc95a93d25511d4b6b914c48c2922bd74a)), closes [#870](https://github.com/attune-io/attune/issues/870)
* repair a stored HPA base that omits a native sidecar ([#1022](https://github.com/attune-io/attune/issues/1022)) ([a1d7282](https://github.com/attune-io/attune/commit/a1d7282ab466daf605114bb49406585cad3d7b2c))
* require secret get access on namespace defaults ([#994](https://github.com/attune-io/attune/issues/994)) ([84e3719](https://github.com/attune-io/attune/commit/84e371967ecd69f6d3685cb2f9fe3722acf2d90d))
* resize current daemonset pods and skip in-progress rollouts ([#947](https://github.com/attune-io/attune/issues/947)) ([ae7f067](https://github.com/attune-io/attune/commit/ae7f067455bf9a05951cacbaefb777ece06f679a))
* restore namespace-defaults rows in the configuration reference ([#916](https://github.com/attune-io/attune/issues/916)) ([48d9b63](https://github.com/attune-io/attune/commit/48d9b63f5fc957947aeb9ce7ee4ef18efd72e99d))
* retry an HPA retune when the update conflicts ([#1004](https://github.com/attune-io/attune/issues/1004)) ([98c44e4](https://github.com/attune-io/attune/commit/98c44e49c64bb5e3c6ef8dc84e80974d4c70e191))
* round capped memory requests up to a whole byte ([#1013](https://github.com/attune-io/attune/issues/1013)) ([1f023e8](https://github.com/attune-io/attune/commit/1f023e8b883a89ab6dfd872a488f763e05011e45))
* round scaled memory limits up to a whole byte ([#984](https://github.com/attune-io/attune/issues/984)) ([d9f46ba](https://github.com/attune-io/attune/commit/d9f46bac5a8941fc20817a87bd112376ae8c9015))
* scale CloudWatch CPU as millicores by default ([#892](https://github.com/attune-io/attune/issues/892)) ([85a2a30](https://github.com/attune-io/attune/commit/85a2a301af4b7a1f055092f846ba7d9fdbff2659)), closes [#865](https://github.com/attune-io/attune/issues/865)
* scale HPA CPU targets from the full pod total ([#896](https://github.com/attune-io/attune/issues/896)) ([4269a96](https://github.com/attune-io/attune/commit/4269a9690a334b02044a3ae2756f3d1824ed9f14))
* scope tenant metrics access to the policy namespace ([#1033](https://github.com/attune-io/attune/issues/1033)) ([b5a3f6e](https://github.com/attune-io/attune/commit/b5a3f6e5d7a8843ff44f460e3bedf271dfd92e50))
* show budget caps in explain and on deferred resize events ([#915](https://github.com/attune-io/attune/issues/915)) ([479877d](https://github.com/attune-io/attune/commit/479877d20d7e9a43f1568b22e34e59db473071c1))
* size ReplicaSet pods at create when the selector matches ([#891](https://github.com/attune-io/attune/issues/891)) ([02d77f9](https://github.com/attune-io/attune/commit/02d77f994ade7a4e53422052bff6b922fd8475e0))
* skip daemonset pods when controllerrevisions cannot be listed ([#919](https://github.com/attune-io/attune/issues/919)) ([77af9dc](https://github.com/attune-io/attune/commit/77af9dc62427b28d3ab9b1ce694d99f876143663))
* skip in-place resize when it would change QoS class ([#894](https://github.com/attune-io/attune/issues/894)) ([fa02aeb](https://github.com/attune-io/attune/commit/fa02aeb49f9e0a8abeadae194c07f42908ed430f))
* stop treating an omitted maxAllowed as 4000m and 8Gi ([#893](https://github.com/attune-io/attune/issues/893)) ([4f44c4f](https://github.com/attune-io/attune/commit/4f44c4f413863f75f1abe8f08cde59ce7cafbef5))
* unwind in-flight resizes when tenant metrics are rejected ([#1034](https://github.com/attune-io/attune/issues/1034)) ([067b6fe](https://github.com/attune-io/attune/commit/067b6fe0d80db93d98afa6838074112aa638f98d))
* wait to promote a canary until the SLO window elapses ([#1007](https://github.com/attune-io/attune/issues/1007)) ([b062592](https://github.com/attune-io/attune/commit/b0625925ef784aa0ac2dbe26a0040b4a90a0e34e))


### Reverts

* put back the rollout, cooldown, datadog, and default fixes ([#918](https://github.com/attune-io/attune/issues/918)) ([eb066af](https://github.com/attune-io/attune/commit/eb066aff0822563222b09fa8e6edf7bc22a9ef67))

## [0.1.32](https://github.com/attune-io/attune/compare/v0.1.31...v0.1.32) (2026-09-24)


### Bug Fixes

* do not grow a request when the usage percentile is missing ([#858](https://github.com/attune-io/attune/issues/858)) ([73615f4](https://github.com/attune-io/attune/commit/73615f432e87fa64f81429c9dfcd0fecb159de7c))
* honor bounds, budget caps, selectors, and metric pod filters ([#852](https://github.com/attune-io/attune/issues/852)) ([5784e6e](https://github.com/attune-io/attune/commit/5784e6e95dd36afcc69e3ca3b6e84be41bead1bf))
* keep CloudWatch owner matches off sibling names ([#860](https://github.com/attune-io/attune/issues/860)) ([5ac960a](https://github.com/attune-io/attune/commit/5ac960a23ce91afd75d02f8139f824679cce6f12))
* keep gitops drift on the right workload after a merged branch ([#857](https://github.com/attune-io/attune/issues/857)) ([0f862b0](https://github.com/attune-io/attune/commit/0f862b026ba48a57a5877f14fdf610a7010fbbd8))
* keep increase budget when the clock steps back or revert fails ([#856](https://github.com/attune-io/attune/issues/856)) ([b198a6d](https://github.com/attune-io/attune/commit/b198a6d55abc0df0069baa88a1917e9bc9e52c6c))
* match CloudWatch controller names and keep percentile samples ([#859](https://github.com/attune-io/attune/issues/859)) ([a595b54](https://github.com/attune-io/attune/commit/a595b544700d066e23f830dcf218a7158a1f4c4e))
* request workflows permission for operatorhub fork pushes ([#850](https://github.com/attune-io/attune/issues/850)) ([5d9e04b](https://github.com/attune-io/attune/commit/5d9e04baec4d43bf514445dcc1f3602228e6765e))

## [0.1.31](https://github.com/attune-io/attune/compare/v0.1.30...v0.1.31) (2026-09-22)


### Features

* operator datadog key and olm query serviceaccount ([#841](https://github.com/attune-io/attune/issues/841)) ([8e55483](https://github.com/attune-io/attune/commit/8e55483a4bc9d142a650883e94d2dec5ceff4a98)), closes [#836](https://github.com/attune-io/attune/issues/836) [#839](https://github.com/attune-io/attune/issues/839)
* operator prometheus identity for cluster-wide auth ([#828](https://github.com/attune-io/attune/issues/828)) ([8beea77](https://github.com/attune-io/attune/commit/8beea7759d09196d4a390127f7544db1bd077c6a))


### Bug Fixes

* block rebinding onto the alibaba metadata address ([#848](https://github.com/attune-io/attune/issues/848)) ([7fb4119](https://github.com/attune-io/attune/commit/7fb41191c733041ae69a014ca8b8873a4c9e1063))
* keep a cached query token when refresh fails ([#843](https://github.com/attune-io/attune/issues/843)) ([6d20d1f](https://github.com/attune-io/attune/commit/6d20d1fb5d8417c9c0ef1024dcdb65b4a90c6ecb))
* publish the clamped recommendation confidence ([#846](https://github.com/attune-io/attune/issues/846)) ([7f1bd46](https://github.com/attune-io/attune/commit/7f1bd4671022c94d00c6b4c086f3a9392887087a))
* reject non-canonical loopback and metadata addresses ([#845](https://github.com/attune-io/attune/issues/845)) ([4acf81b](https://github.com/attune-io/attune/commit/4acf81bc99319a2377a76a5ffa85b4e890dc45f3))

## [0.1.30](https://github.com/attune-io/attune/compare/v0.1.29...v0.1.30) (2026-09-20)


### Bug Fixes

* count only CPU datapoints while memoryFromCpuRatio waits ([#822](https://github.com/attune-io/attune/issues/822)) ([520cb69](https://github.com/attune-io/attune/commit/520cb69724f31927e41ba5e3735920563a32cae2))
* hold memoryFromCpuRatio until cpu samples exist ([#820](https://github.com/attune-io/attune/issues/820)) ([bc784f7](https://github.com/attune-io/attune/commit/bc784f72f986575bc24e5d82f1bd7a8c598fc808))
* reuse ratio-derived recs across cpu gaps ([#823](https://github.com/attune-io/attune/issues/823)) ([e3efab1](https://github.com/attune-io/attune/commit/e3efab147ccd5c32cfd41d72c3eec7c07ba08217))

## [0.1.29](https://github.com/attune-io/attune/compare/v0.1.28...v0.1.29) (2026-09-18)


### Bug Fixes

* close post-0.1.26 resize apply gaps from review wave ([#816](https://github.com/attune-io/attune/issues/816)) ([7684a49](https://github.com/attune-io/attune/commit/7684a497a6936609b8ffbb29cb637bc9f3b89503)), closes [#801](https://github.com/attune-io/attune/issues/801) [#802](https://github.com/attune-io/attune/issues/802) [#803](https://github.com/attune-io/attune/issues/803) [#804](https://github.com/attune-io/attune/issues/804) [#805](https://github.com/attune-io/attune/issues/805) [#806](https://github.com/attune-io/attune/issues/806) [#807](https://github.com/attune-io/attune/issues/807) [#808](https://github.com/attune-io/attune/issues/808) [#809](https://github.com/attune-io/attune/issues/809) [#810](https://github.com/attune-io/attune/issues/810) [#811](https://github.com/attune-io/attune/issues/811) [#812](https://github.com/attune-io/attune/issues/812) [#813](https://github.com/attune-io/attune/issues/813) [#814](https://github.com/attune-io/attune/issues/814) [#815](https://github.com/attune-io/attune/issues/815)
* emit oneshot envelope skip when every replica is blocked ([#817](https://github.com/attune-io/attune/issues/817)) ([cc8410e](https://github.com/attune-io/attune/commit/cc8410eca79c5d47eb34702ec42afea68fe448f8))
* fail-closed create and boost apply paths ([#781](https://github.com/attune-io/attune/issues/781)) ([e7bcb26](https://github.com/attune-io/attune/commit/e7bcb266c79c95388467f611a72d61d2e9429dce))
* preserve extended resources and close resize apply gaps ([#800](https://github.com/attune-io/attune/issues/800)) ([3156e6a](https://github.com/attune-io/attune/commit/3156e6ad1dbd7952ac35d5d2e3abc266f4fe259c))

## [0.1.28](https://github.com/attune-io/attune/compare/v0.1.27...v0.1.28) (2026-09-16)


### Features

* centralize cluster capabilities discovery ([#758](https://github.com/attune-io/attune/issues/758)) ([68c63b2](https://github.com/attune-io/attune/commit/68c63b257c5df4d11e2ffb08821c7a1fd11ad23b))
* detect cgroup v2 in kubectl attune doctor ([#761](https://github.com/attune-io/attune/issues/761)) ([2db9416](https://github.com/attune-io/attune/commit/2db94163c54440173a96c175b364e48b7e3ca916)), closes [#753](https://github.com/attune-io/attune/issues/753)
* persist and create-size pod-level resource envelopes ([#764](https://github.com/attune-io/attune/issues/764)) ([997d3da](https://github.com/attune-io/attune/commit/997d3dac2ab27033394932ff0b4e983fda9d2f3f)), closes [#756](https://github.com/attune-io/attune/issues/756)
* raise pod-level resource envelope on live resize ([#763](https://github.com/attune-io/attune/issues/763)) ([f7ed022](https://github.com/attune-io/attune/commit/f7ed022137a85f88400fc9be0d97321449410216)), closes [#755](https://github.com/attune-io/attune/issues/755)
* treat hpa scaled-to-zero as distinct from manual zero ([#762](https://github.com/attune-io/attune/issues/762)) ([a8c4ee6](https://github.com/attune-io/attune/commit/a8c4ee634466a2ddc26cc4b02ad44e9ee4ed9e27))


### Bug Fixes

* classify oomkill without a later finishedat ([#777](https://github.com/attune-io/attune/issues/777)) ([4f1cde4](https://github.com/attune-io/attune/commit/4f1cde475d65cee8d249ef5addc76ba00496a0d1))
* fail closed when listing vpas for conflict check ([#774](https://github.com/attune-io/attune/issues/774)) ([a55cb92](https://github.com/attune-io/attune/commit/a55cb928478aa7ceb3ec0b2679fd4142bc57abd6))
* harden vpa source and hpa idle edges ([#767](https://github.com/attune-io/attune/issues/767)) ([02da154](https://github.com/attune-io/attune/commit/02da1542dea4d5f22d14f15c791dfd1f7ba8ab9e))
* hold omitted vpa resources from live pods not only the template ([#772](https://github.com/attune-io/attune/issues/772)) ([a4d49bb](https://github.com/attune-io/attune/commit/a4d49bb83b326be1aad89c2c8d4d83fafab47759))
* hold omitted vpa target resources instead of treating them as zero ([#770](https://github.com/attune-io/attune/issues/770)) ([aac5212](https://github.com/attune-io/attune/commit/aac52121f540c59e1a0d8c5e9c7498b04ed999fb))
* list pods when metrics sampling is unlimited ([#773](https://github.com/attune-io/attune/issues/773)) ([e9bf7fd](https://github.com/attune-io/attune/commit/e9bf7fddf196bd328ca4b70c053091d682e30dbb))
* rename attune noop event to ResizeUnchanged ([#760](https://github.com/attune-io/attune/issues/760)) ([4bdfa7f](https://github.com/attune-io/attune/commit/4bdfa7f5c1a7eb77953a9d97ec54e22b37597fe4)), closes [#757](https://github.com/attune-io/attune/issues/757)
* show vpa and hpa list blocks in kubectl attune status ([#775](https://github.com/attune-io/attune/issues/775)) ([bb54a94](https://github.com/attune-io/attune/commit/bb54a94371ca0c8ff2f7a45bcfaa52656704b407))
* skip envelope e2e when live pods have no spec.resources ([#769](https://github.com/attune-io/attune/issues/769)) ([eb308e6](https://github.com/attune-io/attune/commit/eb308e6e60ae953321881f69f6f393f77a88fa19)), closes [#768](https://github.com/attune-io/attune/issues/768)
* skip template persist when live envelope list fails ([#771](https://github.com/attune-io/attune/issues/771)) ([4109e48](https://github.com/attune-io/attune/commit/4109e487c811543dfea4d365f28aa2d06bedae28))
* skip vpa conflict when updateMode is Off ([#766](https://github.com/attune-io/attune/issues/766)) ([2193938](https://github.com/attune-io/attune/commit/2193938948e7a9b8ee90d732af72d24716db2748))

## [0.1.27](https://github.com/attune-io/attune/compare/v0.1.26...v0.1.27) (2026-09-11)


### Features

* add per-minute resize increase rate caps ([#707](https://github.com/attune-io/attune/issues/707)) ([8382355](https://github.com/attune-io/attune/commit/838235566ea585b24b2babcd6cca8fb1c6408ca0)), closes [#698](https://github.com/attune-io/attune/issues/698)
* deprecate per-cycle increase caps and e2e the rate bucket ([#710](https://github.com/attune-io/attune/issues/710)) ([3a7d9e1](https://github.com/attune-io/attune/commit/3a7d9e174fa517071f275ca93a6608ab88e06f02))
* name safety lifecycle and retry v1.32 resize verify ([#711](https://github.com/attune-io/attune/issues/711)) ([8644915](https://github.com/attune-io/attune/commit/8644915f1e1ce6abecf5d93a912d383e6ae9827e))
* namespace freeze kill-switch and oneshot apply safety ([#685](https://github.com/attune-io/attune/issues/685)) ([4749a79](https://github.com/attune-io/attune/commit/4749a7910e5379947875ce8bc13a882c0a3acefd))


### Bug Fixes

* allow recommend cronjob create initial sizing ([#732](https://github.com/attune-io/attune/issues/732)) ([78a62c7](https://github.com/attune-io/attune/commit/78a62c7001c50064b2062cfb119ad2629ad00dfa))
* apply startup cpu boost on create and skip shrink ([#730](https://github.com/attune-io/attune/issues/730)) ([8893840](https://github.com/attune-io/attune/commit/8893840345df079d2a277f1a2b71b52e54ef65db))
* cap hpa dest leftover from applied cpu after requestsandlimits ([#727](https://github.com/attune-io/attune/issues/727)) ([0595478](https://github.com/attune-io/attune/commit/0595478cf0614125a8d9a618cd4b5a45d22b3e70))
* clamp leftover dest limits on create, persist, and resize ([#721](https://github.com/attune-io/attune/issues/721)) ([fbfb1bb](https://github.com/attune-io/attune/commit/fbfb1bb1bf9f0a6fb1681811529694d29b056ed0))
* close review-wave holes in safety, webhook, and ci ([#720](https://github.com/attune-io/attune/issues/720)) ([fce51d3](https://github.com/attune-io/attune/commit/fce51d36b6ac2b39454a3bbb27f435acb97a4fe4)), closes [#712](https://github.com/attune-io/attune/issues/712) [#714](https://github.com/attune-io/attune/issues/714) [#715](https://github.com/attune-io/attune/issues/715) [#716](https://github.com/attune-io/attune/issues/716) [#717](https://github.com/attune-io/attune/issues/717) [#718](https://github.com/attune-io/attune/issues/718) [#719](https://github.com/attune-io/attune/issues/719)
* dest-cap startup boost to rec dest when limits are controlled ([#734](https://github.com/attune-io/attune/issues/734)) ([cf6acff](https://github.com/attune-io/attune/commit/cf6acffa04db0a51cc5e778732a2270ddc425090))
* emit ResizeDeferred on dest cpu clamp at target ([#722](https://github.com/attune-io/attune/issues/722)) ([3472f6b](https://github.com/attune-io/attune/commit/3472f6b255eb229b9075bb82b8b2588c27bfef8e))
* filter the resize plan by budget and retry stale InProgress ([#709](https://github.com/attune-io/attune/issues/709)) ([817a642](https://github.com/attune-io/attune/commit/817a6427de5a90df69c03042bcbf5f3e4a0f476e)), closes [#697](https://github.com/attune-io/attune/issues/697)
* inherit attune defaults provider in wizard ([#728](https://github.com/attune-io/attune/issues/728)) ([5956d91](https://github.com/attune-io/attune/commit/5956d912f6ce1604881bab11468d50c51e7d7070))
* inherit metrics source, guaranteed boost dest, budget remainder ([#741](https://github.com/attune-io/attune/issues/741)) ([d1f5bca](https://github.com/attune-io/attune/commit/d1f5bca2106349f01dcf712d8edd278435432830)), closes [#735](https://github.com/attune-io/attune/issues/735) [#736](https://github.com/attune-io/attune/issues/736) [#737](https://github.com/attune-io/attune/issues/737) [#738](https://github.com/attune-io/attune/issues/738) [#739](https://github.com/attune-io/attune/issues/739) [#740](https://github.com/attune-io/attune/issues/740)
* keep dest leftover limits and retune hpa from applied cpu ([#723](https://github.com/attune-io/attune/issues/723)) ([7b599fd](https://github.com/attune-io/attune/commit/7b599fd33525f1006cf3ecc47d6c50980ffaf585))
* keep safety revert running during namespace freeze ([#686](https://github.com/attune-io/attune/issues/686)) ([f119744](https://github.com/attune-io/attune/commit/f119744afb2948489ca06ee22f3a1957a0dc3ae7))
* live-get pod before Infeasible eviction ([#673](https://github.com/attune-io/attune/issues/673)) ([aa4d4df](https://github.com/attune-io/attune/commit/aa4d4df6f44f0f3b2e145e0d5c7443df07132015))
* match clamped revert target for safety restore retry ([#688](https://github.com/attune-io/attune/issues/688)) ([7603609](https://github.com/attune-io/attune/commit/7603609e7dd6fe7d64476d492126b7632208a0aa))
* match cronjob create sizing through the owning job ([#731](https://github.com/attune-io/attune/issues/731)) ([4812ada](https://github.com/attune-io/attune/commit/4812adaf02abde0b57d77458e54045d5ffb9697b))
* merge attune defaults into create initial sizing ([#725](https://github.com/attune-io/attune/issues/725)) ([e2d112a](https://github.com/attune-io/attune/commit/e2d112a0a6ca79d390619c2c0825780492beb8a6))
* observe and plan selected pods before concurrent apply ([#704](https://github.com/attune-io/attune/issues/704)) ([d12d5e5](https://github.com/attune-io/attune/commit/d12d5e58ef0d6b9dab1f1a638ce8e9b988a47680)), closes [#697](https://github.com/attune-io/attune/issues/697)
* oneshot remaining replicas and restore template on revert ([#682](https://github.com/attune-io/attune/issues/682)) ([78d4692](https://github.com/attune-io/attune/commit/78d46925a601ef30b7e71e42e8218629796cae38))
* oneshot treat clamped memory as already at target ([#683](https://github.com/attune-io/attune/issues/683)) ([dc47e37](https://github.com/attune-io/attune/commit/dc47e377a53b86b31468429ff92c70facead55c6))
* oneshot walk past blocked first replica ([#684](https://github.com/attune-io/attune/issues/684)) ([9085c8e](https://github.com/attune-io/attune/commit/9085c8ef1db2372f2482f53592d26d08200e95c8))
* persist dest-clamped apply to after successful resize ([#729](https://github.com/attune-io/attune/issues/729)) ([8965345](https://github.com/attune-io/attune/commit/896534502aeb76856ba0f1d8ed2f0bfdca7be4db))
* persist startup-boost annotation and cap defaults maxallowed ([#669](https://github.com/attune-io/attune/issues/669)) ([140573c](https://github.com/attune-io/attune/commit/140573c92dbcfcba7d884df582f886c57ce0f16c))
* persist template after eviction and harden e2e contracts ([#679](https://github.com/attune-io/attune/issues/679)) ([a6fece1](https://github.com/attune-io/attune/commit/a6fece15baaa4d6cb82d16b9bbdeb0dd8e7f4324))
* persist template after hold and stale current ([#680](https://github.com/attune-io/attune/issues/680)) ([2c49de1](https://github.com/attune-io/attune/commit/2c49de194025821d231cb7dbca7ec9fce53e51eb))
* plan container resizes before claiming cycle budget ([#703](https://github.com/attune-io/attune/issues/703)) ([2e2d03e](https://github.com/attune-io/attune/commit/2e2d03e8a3a68905a15c1faf31ad0f76a2796115)), closes [#697](https://github.com/attune-io/attune/issues/697)
* prefer live pod state for floor, skip, and last-replica eviction ([#677](https://github.com/attune-io/attune/issues/677)) ([de1d45d](https://github.com/attune-io/attune/commit/de1d45dea8a0fd6e1d2ed2e4863d25a3dd01c0b2))
* preserve extended resources and cut steady-state live gets ([#700](https://github.com/attune-io/attune/issues/700)) ([2afbd9a](https://github.com/attune-io/attune/commit/2afbd9aa33a6aba28247579b26b5fd0bc53b54fa))
* resolve applied targets through one clamp-floor-raise path ([#702](https://github.com/attune-io/attune/issues/702)) ([5242534](https://github.com/attune-io/attune/commit/524253453fa78b159e9159a38868dee500df1781)), closes [#697](https://github.com/attune-io/attune/issues/697)
* retry safety restore and fail-closed observation cleanup ([#687](https://github.com/attune-io/attune/issues/687)) ([c9ee511](https://github.com/attune-io/attune/commit/c9ee511d5c8bc21e9116deaf8aad5e7ce650f5c6))
* share stale-current usage floor and revert raise ([#701](https://github.com/attune-io/attune/issues/701)) ([a500c36](https://github.com/attune-io/attune/commit/a500c36bd35d77fee6105a5dd64ec7fa07f66e39)), closes [#697](https://github.com/attune-io/attune/issues/697)
* stop inventing CREATE boost dest and keep expiry on qos skip ([#742](https://github.com/attune-io/attune/issues/742)) ([10adcd0](https://github.com/attune-io/attune/commit/10adcd05791871a8122f531868800a756fb947ae))

## [0.1.26](https://github.com/attune-io/attune/compare/v0.1.25...v0.1.26) (2026-09-05)


### Features

* add a-f waste grade to kubectl attune recommendations ([#604](https://github.com/attune-io/attune/issues/604)) ([15b350b](https://github.com/attune-io/attune/commit/15b350b769709362edcfd66bdb1e24356069f7b3)), closes [#602](https://github.com/attune-io/attune/issues/602)
* mark under-provisioned recommendations as u ([#606](https://github.com/attune-io/attune/issues/606)) ([1b6d8a6](https://github.com/attune-io/attune/commit/1b6d8a661920a8bf0f2fb4ae8debde58c7550e11)), closes [#605](https://github.com/attune-io/attune/issues/605)


### Bug Fixes

* bound stale reuse, fix cloudwatch search, and allow private gitops ([#620](https://github.com/attune-io/attune/issues/620)) ([e10c176](https://github.com/attune-io/attune/commit/e10c176e8c36c9102c9e24bd0c49519d247001a1)), closes [#614](https://github.com/attune-io/attune/issues/614) [#615](https://github.com/attune-io/attune/issues/615) [#616](https://github.com/attune-io/attune/issues/616) [#617](https://github.com/attune-io/attune/issues/617) [#618](https://github.com/attune-io/attune/issues/618) [#619](https://github.com/attune-io/attune/issues/619)
* cut extra live Gets on safety observation and neighbor lists ([#661](https://github.com/attune-io/attune/issues/661)) ([f2edea5](https://github.com/attune-io/attune/commit/f2edea5d00abb8eaf5f6bf9fc9757406234d7ef1))
* datadog app-key cache and nan-inf sample accounting ([#653](https://github.com/attune-io/attune/issues/653)) ([a40ca10](https://github.com/attune-io/attune/commit/a40ca1018d1b4638959ba44effbd29fabc0f792f))
* do not apply template requests on one-sided sample gaps ([#625](https://github.com/attune-io/attune/issues/625)) ([77dc154](https://github.com/attune-io/attune/commit/77dc15447df7d3f30c371f4598ebcadaf32f3497))
* do not immediately revert a resize for transient notready ([#627](https://github.com/attune-io/attune/issues/627)) ([44c3c56](https://github.com/attune-io/attune/commit/44c3c564f2e17b037649c7ca5fda642adda9bac0))
* emit MetricsUnavailable and extract recommendContainer ([#654](https://github.com/attune-io/attune/issues/654)) ([4c6fcfd](https://github.com/attune-io/attune/commit/4c6fcfd803c42696a1211e143c5770e6231b9dde))
* fail closed on policy list errors and harden metrics boundaries ([#660](https://github.com/attune-io/attune/issues/660)) ([cfd6961](https://github.com/attune-io/attune/commit/cfd696134096a009ca5b26054a7e1bf7e4bdeaab))
* filter fossa k8s client vulnerability false positives ([#600](https://github.com/attune-io/attune/issues/600)) ([2aab348](https://github.com/attune-io/attune/commit/2aab348bc4d80ed0b5a93b500830e7b1fb8db851))
* honor quota aliases, pin gitops dial, and warn doctor skips ([#621](https://github.com/attune-io/attune/issues/621)) ([37799c3](https://github.com/attune-io/attune/commit/37799c34576362ef005215a8d976717dfb5e65f4))
* inherit defaults, sanitize query urls, and preserve hpa targets ([#603](https://github.com/attune-io/attune/issues/603)) ([38e8e3c](https://github.com/attune-io/attune/commit/38e8e3c2021d6934e1afb313055934fa5e424963))
* log Metrics query timeout instead of Prometheus ([#656](https://github.com/attune-io/attune/issues/656)) ([9a03d4d](https://github.com/attune-io/attune/commit/9a03d4dc79d6d98a8340e0d7f9b3f667be911b6b))
* mark recommendations stale when prometheus returns no data ([#610](https://github.com/attune-io/attune/issues/610)) ([812dbd9](https://github.com/attune-io/attune/commit/812dbd90754a7aa49aaf51f82c2f04326b02b27c))
* match gitlab mrs to basebranch and tighten gitops tests ([#622](https://github.com/attune-io/attune/issues/622)) ([9b59d4d](https://github.com/attune-io/attune/commit/9b59d4d2a79f37107d8c0e7c4d75019ede2f9f07))
* pin memory maxallowed in version-aware limit e2e ([#613](https://github.com/attune-io/attune/issues/613)) ([5080ff5](https://github.com/attune-io/attune/commit/5080ff5edbd9a1ea4166869e021c8b63e8801fb0))
* prefer last rec over template-live and drop leftover limits on hold ([#626](https://github.com/attune-io/attune/issues/626)) ([771d269](https://github.com/attune-io/attune/commit/771d2691e655cfc56e4f4ac8dd889b444111b145))
* skip stale rec display and bound k3d e2e cleanup ([#609](https://github.com/attune-io/attune/issues/609)) ([05bc3a1](https://github.com/attune-io/attune/commit/05bc3a165562ee7cd2a5cc5c35092fc5c3c3ee52))
* skip stale recs on remaining apply paths ([#611](https://github.com/attune-io/attune/issues/611)) ([1f8cada](https://github.com/attune-io/attune/commit/1f8cada4494f7d9996b5541f4dacfb341fca5360))
* stop gitlab label wipe and empty rebase bootstrap ([#624](https://github.com/attune-io/attune/issues/624)) ([35a598d](https://github.com/attune-io/attune/commit/35a598d1de07589337c641a0e2e287c176dc148e))
* use Metrics query wording and lock jitter skip ([#655](https://github.com/attune-io/attune/issues/655)) ([767c7a8](https://github.com/attune-io/attune/commit/767c7a8d6d9a5d563e0a72af30e7a1407d27cd9c))

## [0.1.25](https://github.com/attune-io/attune/compare/v0.1.24...v0.1.25) (2026-08-25)


### Features

* add kubectl attune doctor preflight ([#582](https://github.com/attune-io/attune/issues/582)) ([18fd82a](https://github.com/attune-io/attune/commit/18fd82a416634b4f5ec00664190fa168cce6d9fd))
* isolate cooldown, canary, and node neighbor budget ([#571](https://github.com/attune-io/attune/issues/571)) ([14b5ba4](https://github.com/attune-io/attune/commit/14b5ba4ff15709780e22c7ce1cad91ae900b989d))


### Bug Fixes

* apply create sizing for selector canary policies ([#574](https://github.com/attune-io/attune/issues/574)) ([7950b86](https://github.com/attune-io/attune/commit/7950b866c5ed8e3789e7e23925ee26dba5616132))
* create-size after in-place success and add isolation e2e ([#575](https://github.com/attune-io/attune/issues/575)) ([00be48a](https://github.com/attune-io/attune/commit/00be48a4c1cd590103be71f894bac6d72f8e033c))
* default helm image tag to bare appVersion ([#554](https://github.com/attune-io/attune/issues/554)) ([e3c2d2a](https://github.com/attune-io/attune/commit/e3c2d2a792298f0e8f223bd1942025857a59b70d))
* grant status patch rbac and add csv output ([#581](https://github.com/attune-io/attune/issues/581)) ([a2bd4e9](https://github.com/attune-io/attune/commit/a2bd4e9b696647a63405a22c3b3e4b2f688c347c))
* keep kubectl attune doctor honest for in-cluster prometheus ([#583](https://github.com/attune-io/attune/issues/583)) ([34a9765](https://github.com/attune-io/attune/commit/34a976593c13625a8e33857a8318e6c3538fec47))
* log canary create skip and cover doctor prometheus ping ([#589](https://github.com/attune-io/attune/issues/589)) ([4aeccac](https://github.com/attune-io/attune/commit/4aeccacd5d8b9434bd2ea5801c430429cf37a868))
* log generateName when create sizing has no pod name ([#587](https://github.com/attune-io/attune/issues/587)) ([66992e4](https://github.com/attune-io/attune/commit/66992e41b5aa353f6aa9db0040a4859c9d94a9bb))
* name recommendations csv last column honestly ([#586](https://github.com/attune-io/attune/issues/586)) ([17791b7](https://github.com/attune-io/attune/commit/17791b7d9060ff6b6cf02d22a14a5ad847f86224))
* per-app canary seed and remaining cooldown requeue ([#572](https://github.com/attune-io/attune/issues/572)) ([d84b567](https://github.com/attune-io/attune/commit/d84b56770a7951634f1c12f0fd5ab667bb57ea0c))
* persist gitops skip state on policy status ([#580](https://github.com/attune-io/attune/issues/580)) ([ae3d3b6](https://github.com/attune-io/attune/commit/ae3d3b61148983a93d6db9ce8bbab6c197a28ad9))
* skip doctor prometheus warn on authenticated 401 ([#585](https://github.com/attune-io/attune/issues/585)) ([152fcb0](https://github.com/attune-io/attune/commit/152fcb05577ce3a2fd3a2dfe8e9eeb6ff9ab4dcb))
* skip extra gitops PRs after upgrade without blocking first live open ([#577](https://github.com/attune-io/attune/issues/577)) ([9a6274b](https://github.com/attune-io/attune/commit/9a6274b9433724ec95abff3c649312c978d37f1b))
* start canary observation after a successful in-place resize ([#568](https://github.com/attune-io/attune/issues/568)) ([8dd730a](https://github.com/attune-io/attune/commit/8dd730a98bda927926b867d046426a4c12a44a22))

## [0.1.24](https://github.com/attune-io/attune/compare/v0.1.23...v0.1.24) (2026-08-24)


### Bug Fixes

* apply policy metrics field rules to AttuneDefaults ([#551](https://github.com/attune-io/attune/issues/551)) ([a557f3d](https://github.com/attune-io/attune/commit/a557f3dff8fd76124b5379d645429b3d1beebdad))
* do not revert resize when annotation persist already committed ([#545](https://github.com/attune-io/attune/issues/545)) ([2b34382](https://github.com/attune-io/attune/commit/2b3438244803d8fa8be918cb348c2d5d7c4255f0)), closes [#544](https://github.com/attune-io/attune/issues/544)
* exclusive metrics provider inherit and fail-closed persist confirm test ([#549](https://github.com/attune-io/attune/issues/549)) ([73270e3](https://github.com/attune-io/attune/commit/73270e3ff4d98ab1d5e71b5c64d30a03172a8927))
* harden helm tags, persist confirm, and defaults merge ([#548](https://github.com/attune-io/attune/issues/548)) ([2240f32](https://github.com/attune-io/attune/commit/2240f3234fc351565e772007a82b71601393e161))
* prefix helm default image tag with v ([#547](https://github.com/attune-io/attune/issues/547)) ([c322956](https://github.com/attune-io/attune/commit/c32295635dbe85b6f29fcccc1cec09ae448ced6f))
* reject multi-provider AttuneDefaults at admission ([#550](https://github.com/attune-io/attune/issues/550)) ([115232d](https://github.com/attune-io/attune/commit/115232d4d2049b74a45452df4a52b1e1eb1fde69))
* skip gitops PR when drift table is unchanged ([#538](https://github.com/attune-io/attune/issues/538)) ([4337106](https://github.com/attune-io/attune/commit/43371060578973f1cf67d666150d771ec077e2ee)), closes [#537](https://github.com/attune-io/attune/issues/537)

## [0.1.23](https://github.com/attune-io/attune/compare/v0.1.22...v0.1.23) (2026-08-18)


### Bug Fixes

* bump go to 1.26.6 and keep dockerfile in sync ([#524](https://github.com/attune-io/attune/issues/524)) ([c8385f0](https://github.com/attune-io/attune/commit/c8385f0710136917ebe76a472f81f65cdb1e3baa))
* harden fleet savings rollup and test assertions ([#533](https://github.com/attune-io/attune/issues/533)) ([971b394](https://github.com/attune-io/attune/commit/971b394125e3a9bd197530c6757af02ecbc146fb))
* reject Inf fleet savings and document jitter skip ([#532](https://github.com/attune-io/attune/issues/532)) ([8170bd7](https://github.com/attune-io/attune/commit/8170bd798643ef624d435989b1e46529ab3bd969))
* skip requeue jitter during InsufficientData bootstrap ([#531](https://github.com/attune-io/attune/issues/531)) ([d73b731](https://github.com/attune-io/attune/commit/d73b731330e8392af082288761c29bfc75d49a4d)), closes [#520](https://github.com/attune-io/attune/issues/520)

## [0.1.22](https://github.com/attune-io/attune/compare/v0.1.21...v0.1.22) (2026-08-10)


### Bug Fixes

* chunk batch throttle queries and harden E2E API wait ([#508](https://github.com/attune-io/attune/issues/508)) ([df7921a](https://github.com/attune-io/attune/commit/df7921a7f270d021da893cd70721961316a22bcc))
* complete batch throttle cache and e2e diag safety ([#507](https://github.com/attune-io/attune/issues/507)) ([617a2a1](https://github.com/attune-io/attune/commit/617a2a139a488876dfd9f01b81b97362f7c8ea3c))
* enable batch throttle through RateLimitedCollector ([#502](https://github.com/attune-io/attune/issues/502)) ([8fd93e9](https://github.com/attune-io/attune/commit/8fd93e94c8b5413f5bc367e17b83170d6cc21458))
* fail-closed node increases and enrich nightly failure issues ([#485](https://github.com/attune-io/attune/issues/485)) ([94ae72f](https://github.com/attune-io/attune/commit/94ae72fa09b4358c9facfbd0ba18e25451999445))
* harden MemoryPressure e2e against kubelet inject race ([#482](https://github.com/attune-io/attune/issues/482)) ([d402238](https://github.com/attune-io/attune/commit/d402238f948120d7682d2128de8bbac8b63cbfb5)), closes [#481](https://github.com/attune-io/attune/issues/481)
* hold MemoryPressure gate against stale node cache ([#476](https://github.com/attune-io/attune/issues/476)) ([26be010](https://github.com/attune-io/attune/commit/26be010d2b5015a3416b6849b72cab7f9c6c118b))
* live node pressure re-check and capacity skip path tests ([#479](https://github.com/attune-io/attune/issues/479)) ([3b7379c](https://github.com/attune-io/attune/commit/3b7379c3ec99bdb419353658114346270de78890))
* mpi scale defaults coverage, explain, and docs ([#496](https://github.com/attune-io/attune/issues/496)) ([9d95268](https://github.com/attune-io/attune/commit/9d95268bc1b3f806088accf657f927f02636d8bd))
* stabilize OOMKill E2E first resize and lychee kind docs ([#510](https://github.com/attune-io/attune/issues/510)) ([cf86b30](https://github.com/attune-io/attune/commit/cf86b30d095178354521b220720d87ef2d0fe858)), closes [#509](https://github.com/attune-io/attune/issues/509)
* trigger main CI after Dependabot auto-merge ([#517](https://github.com/attune-io/attune/issues/517)) ([83c3fdb](https://github.com/attune-io/attune/commit/83c3fdb26b6a4f80b39f9a05a2bd5fb8ef47f6f6))


### Performance Improvements

* close remaining scale gaps for large fleets ([#490](https://github.com/attune-io/attune/issues/490)) ([1d0c3cb](https://github.com/attune-io/attune/commit/1d0c3cb80ae1064e45d98a52abf0c86bd2a34241))
* close residual scale gaps and wire informer filters ([#491](https://github.com/attune-io/attune/issues/491)) ([d42b1a0](https://github.com/attune-io/attune/commit/d42b1a0eda5cb7b3a6a015adf47253e5c262f251))
* scale hot paths for high pod and policy counts ([#488](https://github.com/attune-io/attune/issues/488)) ([6726fed](https://github.com/attune-io/attune/commit/6726fed44d3799920621e10be585b3b03144218e))

## [0.1.21](https://github.com/attune-io/attune/compare/v0.1.20...v0.1.21) (2026-08-04)


### Features

* bootstrap missing GitOps PR head branch from base ([#456](https://github.com/attune-io/attune/issues/456)) ([60af763](https://github.com/attune-io/attune/commit/60af763671a13879d6c42976a8bcca1fa16c4682))
* capacity skip metrics and reclaimed capacity signals ([#448](https://github.com/attune-io/attune/issues/448)) ([91126c2](https://github.com/attune-io/attune/commit/91126c20ada6fda4ebca39200f07d7ba0f9a4f7c))
* deferred and infeasible resize operator UX ([#436](https://github.com/attune-io/attune/issues/436)) ([7133fed](https://github.com/attune-io/attune/commit/7133feda5b863c63ca683d274a7be25fe593764c))
* language runtime profiles for memory resize safety ([#440](https://github.com/attune-io/attune/issues/440)) ([6cb0121](https://github.com/attune-io/attune/commit/6cb0121f3ecefb5b8653561fdc7ae25c6876ed80))
* memory limit decrease usage floor, metrics, and docs ([#447](https://github.com/attune-io/attune/issues/447)) ([ca504ab](https://github.com/attune-io/attune/commit/ca504ab8c39a268fae30ff19f10cbb16a55d60fe)), closes [#444](https://github.com/attune-io/attune/issues/444) [#428](https://github.com/attune-io/attune/issues/428)
* multi-cluster fleet observability and cluster report export ([#452](https://github.com/attune-io/attune/issues/452)) ([a84f2d8](https://github.com/attune-io/attune/commit/a84f2d867383da5224938b8f1c946180d8386112))
* node pressure-aware resize skips and bin-packing docs ([#441](https://github.com/attune-io/attune/issues/441)) ([80e497e](https://github.com/attune-io/attune/commit/80e497ecbfcd3dde136f3ef78bd302b89942c9a6))
* opt-in GitOps pull request automation ([#449](https://github.com/attune-io/attune/issues/449)) ([6868470](https://github.com/attune-io/attune/commit/6868470176ff1428d9afbccb255da9b87f774a49))
* version-aware memory limit decrease for kubernetes 1.35+ ([#439](https://github.com/attune-io/attune/issues/439)) ([8200cc5](https://github.com/attune-io/attune/commit/8200cc58206627f0c32798c880c899441039d3b9))
* versioned recommendation export schema for GitOps durability ([#438](https://github.com/attune-io/attune/issues/438)) ([a791c90](https://github.com/attune-io/attune/commit/a791c90869e9aec8c7ac55a60744e056080af84a))


### Bug Fixes

* harden GitOps paths, SSRF apiUrl, and refresh dist manifests ([#455](https://github.com/attune-io/attune/issues/455)) ([f4ec8dd](https://github.com/attune-io/attune/commit/f4ec8ddd188ec40eb0ff9d9c15224c4b56997b9c))

## [0.1.20](https://github.com/attune-io/attune/compare/v0.1.19...v0.1.20) (2026-07-14)


### Features

* auto-exclude known mesh/sidecar containers by default ([#400](https://github.com/attune-io/attune/issues/400)) ([9b73e67](https://github.com/attune-io/attune/commit/9b73e674d4a15ae64452896a512a480b985a123d))
* opt-in workload template persistence for Deploy/STS ([#403](https://github.com/attune-io/attune/issues/403)) ([053464e](https://github.com/attune-io/attune/commit/053464ecf21ed266078537df90e59ae139b45f29))
* three-tier defaults merge for cluster and namespace CRs ([#409](https://github.com/attune-io/attune/issues/409)) ([adb3480](https://github.com/attune-io/attune/commit/adb348098ae60722a39cf3c4396ee9f26130a6ed))


### Bug Fixes

* allow template history enums in CRD status schema ([#404](https://github.com/attune-io/attune/issues/404)) ([6c48a20](https://github.com/attune-io/attune/commit/6c48a20ba239116c60ce45c48716a22ea95860dc))
* harden template persistence polish from MPI ([#406](https://github.com/attune-io/attune/issues/406)) ([1ce5ac8](https://github.com/attune-io/attune/commit/1ce5ac8e805e3cdbbc65bf9921e510696ae31e89))


## [0.1.19](https://github.com/attune-io/attune/compare/v0.1.18...v0.1.19) (2026-07-13)


### Bug Fixes

* cap startup boost at maxAllowed and guard NaN/Inf confidence in export ([#388](https://github.com/attune-io/attune/issues/388)) ([fbecbc3](https://github.com/attune-io/attune/commit/fbecbc3c30bd00e4ae2a77c417da1e0214cae551))
* guard NaN/Inf in latestSampleValue and fix stale docs ([#385](https://github.com/attune-io/attune/issues/385)) ([d8eff72](https://github.com/attune-io/attune/commit/d8eff72fc5c503c1304e4bdb20136f57b2f863a6))
* helm defaults template nil guard and schema validation gaps ([#387](https://github.com/attune-io/attune/issues/387)) ([67c0223](https://github.com/attune-io/attune/commit/67c0223a88a93b5ef339113a90fc7352b4127d03))
* remove orphan adjustHPATargets comment fragment ([#398](https://github.com/attune-io/attune/issues/398)) ([1e3119e](https://github.com/attune-io/attune/commit/1e3119ee1e69d229765c207e01236f8336b5e739))
* safety revert over-marking, boost annotation conflict, Datadog NaN/Inf, merge logging ([#389](https://github.com/attune-io/attune/issues/389)) ([d410721](https://github.com/attune-io/attune/commit/d4107212bbc810e633c8b406c7f7cf9d133e4adb))

## [0.1.18](https://github.com/attune-io/attune/compare/v0.1.17...v0.1.18) (2026-07-11)


### Bug Fixes

* bump Go to 1.26.5 for CVE-2026-39822 and GO-2026-5856 ([#381](https://github.com/attune-io/attune/issues/381)) ([b09ead8](https://github.com/attune-io/attune/commit/b09ead8cf01634d18a58399d9a408f8e2c672353))
* verify operator image inside k3d node after import ([#379](https://github.com/attune-io/attune/issues/379)) ([a444dfb](https://github.com/attune-io/attune/commit/a444dfb2e6428b83db27079fce78ffce675cc94f)), closes [#377](https://github.com/attune-io/attune/issues/377)

## [0.1.17](https://github.com/attune-io/attune/compare/v0.1.16...v0.1.17) (2026-07-08)


### Bug Fixes

* auto-approve PRs from attune-release-bot ([#345](https://github.com/attune-io/attune/issues/345)) ([d4fb798](https://github.com/attune-io/attune/commit/d4fb7981fd0e64a05b2b12abd5a4cf98fcd9c3bd))
* dco merge skip, dependabot docs, token perms tightening + rebase helper for best scorecard ([#350](https://github.com/attune-io/attune/issues/350)) ([e301fbd](https://github.com/attune-io/attune/commit/e301fbd62a606797cafa434a1eb1971fbee9c0e6))
* exclude dependabot from auto-approve and allow all semver types in auto-merge ([#355](https://github.com/attune-io/attune/issues/355)) ([e2a667b](https://github.com/attune-io/attune/commit/e2a667bb64a2b1e780dc474e1bf05f94e73cf67a))
* rebase-dependabot.sh missing origin/ prefix and update Dependabot docs ([#356](https://github.com/attune-io/attune/issues/356)) ([c5d8c67](https://github.com/attune-io/attune/commit/c5d8c67a19ab202b8cb52ace3f0930e6892f15b4))

## [0.1.16](https://github.com/attune-io/attune/compare/v0.1.15...v0.1.16) (2026-06-21)


### Features

* support optional RELEASE_NOTES.md override for curated release notes ([#339](https://github.com/attune-io/attune/issues/339)) ([dca0a52](https://github.com/attune-io/attune/commit/dca0a524f40fc83d007734a70805fa267d9dcf7f))


### Bug Fixes

* add retry and caching to cert-manager manifest download in e2e-nightly ([#324](https://github.com/attune-io/attune/issues/324)) ([3d232b7](https://github.com/attune-io/attune/commit/3d232b7be39da3324b02315da3ffa1d70ad6897f)), closes [#322](https://github.com/attune-io/attune/issues/322)
* e2e transient download failures with cached Chainsaw and helm retry ([#321](https://github.com/attune-io/attune/issues/321)) ([49855a3](https://github.com/attune-io/attune/commit/49855a31a921ec4f9c2e39aef13a440823f23c57)), closes [#317](https://github.com/attune-io/attune/issues/317)
* filter FOSSA false positive for pinned k8s.io/client-go ([#334](https://github.com/attune-io/attune/issues/334)) ([11ae86b](https://github.com/attune-io/attune/commit/11ae86b550b1bd4ba4dc94a01c41e9526d8b5d76))
* remove confidence floor and add QoS-aware HPA target cap ([#335](https://github.com/attune-io/attune/issues/335)) ([f92e9d4](https://github.com/attune-io/attune/commit/f92e9d48fe26b530ba347f6989b62cd7bebe6c93))
* unnecessary %% escapes in test messages and invalid jq parent filter ([#314](https://github.com/attune-io/attune/issues/314)) ([82e4670](https://github.com/attune-io/attune/commit/82e4670a6d87b8f3e5d39f66a1ee899c4c897223))
* use feature-gates= (set) instead of += (append) in k3s v1.32 config ([#326](https://github.com/attune-io/attune/issues/326)) ([d8bb805](https://github.com/attune-io/attune/commit/d8bb805b12ef43dd428bbc24de9af7d41121f2a2)), closes [#325](https://github.com/attune-io/attune/issues/325)
* use post-resize CPU limit for HPA QoS-aware cap ([#336](https://github.com/attune-io/attune/issues/336)) ([779ab52](https://github.com/attune-io/attune/commit/779ab52175e2e019fefe1b2780deb571107c6454))

## [0.1.15](https://github.com/attune-io/attune/compare/v0.1.14...v0.1.15) (2026-06-07)


### Bug Fixes

* dashboard metric names, costPricing field names, PromQL escaping, and stale recommendations alert ([#301](https://github.com/attune-io/attune/issues/301)) ([cfd41f1](https://github.com/attune-io/attune/commit/cfd41f119bd7e8e761fd540b2c1793b61afdad74))
* strengthen memory test assertion and cache cert-manager manifest in E2E ([#310](https://github.com/attune-io/attune/issues/310)) ([e379079](https://github.com/attune-io/attune/commit/e379079e5d8bf5167d34c00462625f789f3c9bec))
* use feature-gates+= (append) in k3s config file, not = (replace) ([#300](https://github.com/attune-io/attune/issues/300)) ([bb3922e](https://github.com/attune-io/attune/commit/bb3922e055fe375fcd23e7dcaedac3ed291c06c5)), closes [#299](https://github.com/attune-io/attune/issues/299)
* use k3s config file for v1.32 feature gate instead of CLI args ([#297](https://github.com/attune-io/attune/issues/297)) ([0437ce4](https://github.com/attune-io/attune/commit/0437ce4a48a1aa8ac48bce96195736cafd0523da))

## [0.1.14](https://github.com/attune-io/attune/compare/v0.1.13...v0.1.14) (2026-06-03)


### Features

* implement OpenShift feature annotations support ([#269](https://github.com/attune-io/attune/issues/269)) ([9cfa42b](https://github.com/attune-io/attune/commit/9cfa42b6390e8e02fa7b46a5f02df45cff45065e)), closes [#264](https://github.com/attune-io/attune/issues/264)
* make OpenShift RBAC conditional via openshift.enabled Helm value ([#272](https://github.com/attune-io/attune/issues/272)) ([5fb9804](https://github.com/attune-io/attune/commit/5fb98044da6c0e4060599032c925900ff8657a1b))
* migrate cosign signing from deprecated flags to --bundle format ([#248](https://github.com/attune-io/attune/issues/248)) ([92aa773](https://github.com/attune-io/attune/commit/92aa773d52ec7845cad4d6940992dd516193dd68))


### Bug Fixes

* add fallback cosign signing for re-releases of older tags ([#246](https://github.com/attune-io/attune/issues/246)) ([12a01c1](https://github.com/attune-io/attune/commit/12a01c134f52a0fc6423f8f9478f22e57817629c))
* add missing RBAC for OpenShift TLS profile detection ([#270](https://github.com/attune-io/attune/issues/270)) ([e3fe1f9](https://github.com/attune-io/attune/commit/e3fe1f9da72f5f601cab3dcb46904abe9c054e50))
* cosign fallback signing uses --bundle for newer cosign versions ([#247](https://github.com/attune-io/attune/issues/247)) ([4aa1f93](https://github.com/attune-io/attune/commit/4aa1f9389fecd87b7a637cccbb360c049e75d988)), closes [#241](https://github.com/attune-io/attune/issues/241)
* cycle 19 improvements (RBAC fix, test coverage, doc consistency) ([#250](https://github.com/attune-io/attune/issues/250)) ([44a7014](https://github.com/attune-io/attune/commit/44a7014e5fa8bf709f306d18fc8de0a9a9b6340f))
* dependabot auto-merge signature verification and rebase method ([#267](https://github.com/attune-io/attune/issues/267)) ([6f4abce](https://github.com/attune-io/attune/commit/6f4abceebd63514c6931f79d5bf93c10b3a626ee))
* docs HPA event reason + UpdateStrategy value-to-pointer type ([#255](https://github.com/attune-io/attune/issues/255)) ([050a1d5](https://github.com/attune-io/attune/commit/050a1d5c400e65e1f7a4b778a54eaf2e5e1ebcae))
* handle partial API discovery and fix OpenShift doc log level ([#273](https://github.com/attune-io/attune/issues/273)) ([b549724](https://github.com/attune-io/attune/commit/b549724b0bef6128ef63ec8aac0088c7aaba19cd))
* modernize CRD short names (rsp-&gt;ap, rsd-&gt;ad, rsnd-&gt;and) ([#251](https://github.com/attune-io/attune/issues/251)) ([1783f79](https://github.com/attune-io/attune/commit/1783f79c795e3cffbdfb3fca58c345f50eeda056)), closes [#249](https://github.com/attune-io/attune/issues/249)
* parse Custom TLS profile minTLSVersion on OpenShift clusters ([#276](https://github.com/attune-io/attune/issues/276)) ([5482c4d](https://github.com/attune-io/attune/commit/5482c4dad88a41a0851b0d35ae7479574e4d63f7))
* pin OLM bundle images by digest and add relatedImages ([#263](https://github.com/attune-io/attune/issues/263)) ([5b5ea0f](https://github.com/attune-io/attune/commit/5b5ea0fb987312a29046c039636f646b8324d23e))
* pre-pull and cache k3s node image to prevent E2E cluster creation failures ([#287](https://github.com/attune-io/attune/issues/287)) ([3805728](https://github.com/attune-io/attune/commit/3805728febcb0940aba8677ddcfe0705ece54186))
* re-release workflow skips :latest tags and downstream jobs ([#242](https://github.com/attune-io/attune/issues/242)) ([2b6b5ac](https://github.com/attune-io/attune/commit/2b6b5ac2dc33ed120d748cd8d2c3a234b69bebef)), closes [#241](https://github.com/attune-io/attune/issues/241)
* remove auto-rebase job that silently broke Dependabot CI ([#268](https://github.com/attune-io/attune/issues/268)) ([9896a12](https://github.com/attune-io/attune/commit/9896a12f9531edd4d163aef1cb2995bfb590dcc7))
* rename OLM bundle CSV from attune-operator to attune ([#252](https://github.com/attune-io/attune/issues/252)) ([8bd71e7](https://github.com/attune-io/attune/commit/8bd71e72bccfe4a46bee008eaee0731549d6d0e3))
* resolve tech-debt issues [#278](https://github.com/attune-io/attune/issues/278)-[#281](https://github.com/attune-io/attune/issues/281) ([#283](https://github.com/attune-io/attune/issues/283)) ([0b2ad96](https://github.com/attune-io/attune/commit/0b2ad963f15f6e32d91f6544cf7df3546b66afbc))
* revert failure metric, NaN/Inf guard, and validator mutation ([#277](https://github.com/attune-io/attune/issues/277)) ([e12c537](https://github.com/attune-io/attune/commit/e12c537873297a20972d6f7ea5e1f8e643ca3b83))
* scorecard token-permissions and AI code quality findings ([#289](https://github.com/attune-io/attune/issues/289)) ([18d9497](https://github.com/attune-io/attune/commit/18d9497e01e0148ceee69a0fbbaa73b1db94c503))
* skip Docker build and downstream steps on re-releases ([#244](https://github.com/attune-io/attune/issues/244)) ([c92c9ff](https://github.com/attune-io/attune/commit/c92c9ff37196fc55b82594cb8bfa2248e028ce6e)), closes [#241](https://github.com/attune-io/attune/issues/241)
* skip Docker build on re-release to preserve OLM bundle digest ([#275](https://github.com/attune-io/attune/issues/275)) ([4ed8302](https://github.com/attune-io/attune/commit/4ed83026539863bc9d3ab49727810cbcc108ce16))
* skip Docker build on re-release when Dockerfile.release is missing ([#245](https://github.com/attune-io/attune/issues/245)) ([4f56811](https://github.com/attune-io/attune/commit/4f56811b9a4ff76cfd69ed1fb928373376492cfa)), closes [#241](https://github.com/attune-io/attune/issues/241)
* update Go 1.26.3 to 1.26.4 for stdlib CVE fixes ([#284](https://github.com/attune-io/attune/issues/284)) ([1a098cb](https://github.com/attune-io/attune/commit/1a098cb19ff71dba57763cc61434b64b3ca94bd9))

## [0.1.13](https://github.com/attune-io/attune/compare/v0.1.12...v0.1.13) (2026-06-01)


### Bug Fixes

* add --use-signing-config=false for cosign old bundle format ([#232](https://github.com/attune-io/attune/issues/232)) ([88c7a7f](https://github.com/attune-io/attune/commit/88c7a7fe7f47ccef6a81d07a36bfc73b2ee9e938))
* add cosign signing to GoReleaser and workflow for retroactive release signing ([#228](https://github.com/attune-io/attune/issues/228)) ([365c124](https://github.com/attune-io/attune/commit/365c1240939ada7ab10d5572702591ac70315ddb))
* address 4 GitHub AI code quality findings ([#235](https://github.com/attune-io/attune/issues/235)) ([0c2fbd3](https://github.com/attune-io/attune/commit/0c2fbd3f1ee81db617075bd8013cf9f9443469a1))
* cosign signing with --new-bundle-format=false for scorecard ([#231](https://github.com/attune-io/attune/issues/231)) ([ac9b124](https://github.com/attune-io/attune/commit/ac9b1241b080683095ac02a27945e074d2a61139))
* docs, CI consistency, and demo script fixes from multi-perspective review ([#226](https://github.com/attune-io/attune/issues/226)) ([d300a11](https://github.com/attune-io/attune/commit/d300a114a775114986ce1133d69e0bf538673f17))
* exclude helm.sh from lychee link checks ([#236](https://github.com/attune-io/attune/issues/236)) ([6fe7766](https://github.com/attune-io/attune/commit/6fe77668374bbc42e4f5d37b2930f35c91578fd5))
* pin setup-oras to SHA that includes ORAS CLI 1.3.2 ([#224](https://github.com/attune-io/attune/issues/224)) ([a206aef](https://github.com/attune-io/attune/commit/a206aef889a16d9079f4c3810b7f55ef72e92e94)), closes [#221](https://github.com/attune-io/attune/issues/221)
* switch auto-approve to GITHUB_TOKEN pattern and fix retroactive signing ([#229](https://github.com/attune-io/attune/issues/229)) ([2a096d4](https://github.com/attune-io/attune/commit/2a096d4b8f2469afa7620de85ad31e61c48b6fc9))
* use cosign --bundle flag for SBOM signing ([#213](https://github.com/attune-io/attune/issues/213)) ([afc6026](https://github.com/attune-io/attune/commit/afc602623ba631534f73f9697144ae7e214e3c5b))
* use oras cp for Docker Hub Helm chart push ([#220](https://github.com/attune-io/attune/issues/220)) ([6ecbaee](https://github.com/attune-io/attune/commit/6ecbaeed0221445cc4f4a484f3dd21423769924b)), closes [#218](https://github.com/attune-io/attune/issues/218)

## [0.1.12](https://github.com/attune-io/attune/compare/v0.1.11...v0.1.12) (2026-05-31)


### Bug Fixes

* docker Hub chart separation + nightly E2E install-binary-tool PATH fix ([#208](https://github.com/attune-io/attune/issues/208)) ([f8db24e](https://github.com/attune-io/attune/commit/f8db24e53da35a66aee84e895c0c41bd81c90b3d))
* release pipeline audit fixes ([#207](https://github.com/attune-io/attune/issues/207)) ([4bdb78f](https://github.com/attune-io/attune/commit/4bdb78fab2839ab8f871c2eecc1d4a684fc5b6ff)), closes [#198](https://github.com/attune-io/attune/issues/198) [#199](https://github.com/attune-io/attune/issues/199) [#200](https://github.com/attune-io/attune/issues/200) [#201](https://github.com/attune-io/attune/issues/201) [#202](https://github.com/attune-io/attune/issues/202) [#203](https://github.com/attune-io/attune/issues/203) [#204](https://github.com/attune-io/attune/issues/204) [#205](https://github.com/attune-io/attune/issues/205) [#206](https://github.com/attune-io/attune/issues/206)
* use PAT for OperatorHub upstream PR creation ([#196](https://github.com/attune-io/attune/issues/196)) ([f469ec2](https://github.com/attune-io/attune/commit/f469ec269618d432cbf3514500db44474381a93e)), closes [#195](https://github.com/attune-io/attune/issues/195)

## [0.1.11](https://github.com/attune-io/attune/compare/v0.1.10...v0.1.11) (2026-05-31)


### Bug Fixes

* replace deprecated archives.builds with archives.ids ([#189](https://github.com/attune-io/attune/issues/189)) ([21c3ef3](https://github.com/attune-io/attune/commit/21c3ef346f4eb0437832b8ab0ca9dee1cbab4609))
* use explicit checkout path in operatorhub-pr.sh instead of OLDPWD ([#190](https://github.com/attune-io/attune/issues/190)) ([a118898](https://github.com/attune-io/attune/commit/a11889812f96de0d1e34bfdd5c49c7ebdd815685))

## [0.1.10](https://github.com/attune-io/attune/compare/v0.1.9...v0.1.10) (2026-05-31)


### Features

* add full export mode awareness and `kubectl attune export list` to CLI ([#147](https://github.com/attune-io/attune/issues/147)) ([673217a](https://github.com/attune-io/attune/commit/673217a68b56d8391ab795143358f03564215364))
* add Prometheus metrics for request clamping and NaN/Inf data quality ([#177](https://github.com/attune-io/attune/issues/177)) ([8ab69a3](https://github.com/attune-io/attune/commit/8ab69a380a0a1f39280eaf0c85541844cc1cf8a7)), closes [#174](https://github.com/attune-io/attune/issues/174)
* show all effective fields in kubectl attune explain ([#158](https://github.com/attune-io/attune/issues/158)) ([6df1d9b](https://github.com/attune-io/attune/commit/6df1d9bfadca9dd69357bb41b3f3726ff9989325))


### Bug Fixes

* add observability logging for request clamping and NaN/Inf data quality ([#172](https://github.com/attune-io/attune/issues/172)) ([35d3e65](https://github.com/attune-io/attune/commit/35d3e650b19efc957ad97b952502783fc9341e61))
* **defaults:** merge SLOGuardrails from AttuneDefaults into policies ([e5f106f](https://github.com/attune-io/attune/commit/e5f106f18aa1c365cd42ea4dde940e757f349a98))
* eliminate eventDedup race condition and unbounded map growth ([a2b1f08](https://github.com/attune-io/attune/commit/a2b1f08aec17673591e361f776b9e418d90e8a29))
* guard SLO guardrail query values against NaN and Inf ([#167](https://github.com/attune-io/attune/issues/167)) ([2909801](https://github.com/attune-io/attune/commit/29098016cb4ca0d31cf7449aa3117ca86261ea1c))
* **helm:** set category to monitoring-logging, remove prerelease flag ([a10d5fd](https://github.com/attune-io/attune/commit/a10d5fd50b35bdf442e84911060c02f920ef6f24))
* **helm:** use computed replica count for PDB rendering ([d7fd9ee](https://github.com/attune-io/attune/commit/d7fd9ee2b5408567e9d49085c6a329826266f111))
* orphan cleanup for recommendation ConfigMaps when workloads leave policy scope ([#140](https://github.com/attune-io/attune/issues/140)) ([b280079](https://github.com/attune-io/attune/commit/b28007990f6b9f11106a7716ca76c56894ac2a8c))
* remove untrusted code checkout from pr-size workflow ([#187](https://github.com/attune-io/attune/issues/187)) ([cf5785e](https://github.com/attune-io/attune/commit/cf5785e6aea5df9c980ed72eec13c73bb6e8ed00))
* replace inline Python with jq in orphan-cleanup E2E test ([#153](https://github.com/attune-io/attune/issues/153)) ([d333fe9](https://github.com/attune-io/attune/commit/d333fe9eff8258a66a47912f34f9669f968d34fc)), closes [#150](https://github.com/attune-io/attune/issues/150)
* replace last direct AttunePolicyReconciler struct literal with constructor ([#160](https://github.com/attune-io/attune/issues/160)) ([ecb6b47](https://github.com/attune-io/attune/commit/ecb6b4710985baf6a20f96cb1ff87b72b3c20963)), closes [#141](https://github.com/attune-io/attune/issues/141)
* resolve lint and YAML formatting issues ([#155](https://github.com/attune-io/attune/issues/155)) ([15606f2](https://github.com/attune-io/attune/commit/15606f2781a20b0e29110e18decc04da83bf6162))
* review findings from 24h audit ([#154](https://github.com/attune-io/attune/issues/154)) ([a486428](https://github.com/attune-io/attune/commit/a48642870646e457a33f02ab06106b7047758156))
* **safety:** propagate revert reason to resize history entries ([afdcdfa](https://github.com/attune-io/attune/commit/afdcdfa02279cf513f3c89bc6cca24e36a1b5e58))
* test coverage gaps, data quality alerts, dashboard panels, and SPEC.md metrics ([#184](https://github.com/attune-io/attune/issues/184)) ([78faa77](https://github.com/attune-io/attune/commit/78faa77edf198f41d9c24f1b93e41d3dde6f39da)), closes [#179](https://github.com/attune-io/attune/issues/179) [#180](https://github.com/attune-io/attune/issues/180) [#181](https://github.com/attune-io/attune/issues/181) [#183](https://github.com/attune-io/attune/issues/183)
* update stale DCO reference, add missing CRD metadata, wire verify script ([9a87766](https://github.com/attune-io/attune/commit/9a87766f4b4302355fe883221224f55e48db3647))
* use spec.targetRef.selector in orphan-cleanup E2E test ([#156](https://github.com/attune-io/attune/issues/156)) ([e3d8971](https://github.com/attune-io/attune/commit/e3d89717da574e586669ebceccbd1ceb321145b3))
* **webhook:** validate memoryFromCpuRatio value at admission ([57e754f](https://github.com/attune-io/attune/commit/57e754f5d9f36abeb9ed272370da33c051d3a851))

## [0.1.9](https://github.com/attune-io/attune/compare/v0.1.8...v0.1.9) (2026-05-29)


### Bug Fixes

* **krew:** remove s390x platform (rejected by krew-index validator) ([67a7b8f](https://github.com/attune-io/attune/commit/67a7b8f971425a5ee79520624a60e864e746e7ec))
* **krew:** remove subcommand list from description per maintainer review ([5d96ff3](https://github.com/attune-io/attune/commit/5d96ff37640d25fa060f323701f3457fb49e0c3a))

## [0.1.8](https://github.com/attune-io/attune/compare/v0.1.7...v0.1.8) (2026-05-29)


### Features

* **ci:** automate OperatorHub bundle submission in release workflow ([4aacfa7](https://github.com/attune-io/attune/commit/4aacfa700a6eb94971973091221fe04301d8dd9d)), closes [#131](https://github.com/attune-io/attune/issues/131)
* **helm:** add AttuneBudgetExhausted PrometheusRule alert ([6bc68e3](https://github.com/attune-io/attune/commit/6bc68e3fd29eb4ee06d9c2592caac3ec45698886))
* **krew:** add ppc64le and s390x platform support ([89ae79d](https://github.com/attune-io/attune/commit/89ae79d8a0cb2007b468bed349d5082db07537ca))
* replace personal PAT with GitHub App for OperatorHub PRs ([4804109](https://github.com/attune-io/attune/commit/480410907c8094cdd50234538879d42ae8a22104)), closes [#135](https://github.com/attune-io/attune/issues/135)


### Bug Fixes

* add NaN/Inf guards to remaining ParseFloat call sites ([315801c](https://github.com/attune-io/attune/commit/315801cbe040bf43f5df635faf1e85a557277e42))
* add reviewers to OperatorHub ci.yaml for auto-merge ([a5349c2](https://github.com/attune-io/attune/commit/a5349c2e684ae13a1b8b2998c89fb980525678a2))
* **ci:** disable errexit around E2E gate API polling ([894ca93](https://github.com/attune-io/attune/commit/894ca939b2d0683a5930e302ab6cf88ce1bb0909))
* **ci:** handle transient API failures in E2E lint/unit gate polling ([d70ed2e](https://github.com/attune-io/attune/commit/d70ed2e4961e5b40fbdf2a9f32e993998718e172))
* **ci:** make release workflow idempotent for re-runs ([b698035](https://github.com/attune-io/attune/commit/b698035ee8d0047d178192cc980e7204d356a201))
* **ci:** pass explicit tag_name to softprops/action-gh-release ([fcf0d95](https://github.com/attune-io/attune/commit/fcf0d95c7fdf451bd39b7618c75a26df7ffc2223))
* **ci:** replace E2E gate polling with needs dependency ([b6aeebf](https://github.com/attune-io/attune/commit/b6aeebfa8d22cc73efaf506d875496619a2b3062))
* **ci:** separate API call from jq to prevent gate false-failures ([2a32234](https://github.com/attune-io/attune/commit/2a3223417e48a82251bddf0585f91e0d64b60596))
* **ci:** use GitHub App token for release-please ([247d0d0](https://github.com/attune-io/attune/commit/247d0d01a8a54d478655d02b8663058cf3c5052b))
* **ci:** use SVG logo in OLM bundle and generate icon at build time ([#132](https://github.com/attune-io/attune/issues/132)) ([e47df9a](https://github.com/attune-io/attune/commit/e47df9ae1b171372f2454795abd5c944378d5621))
* **helm:** set operator capability level to Auto Pilot ([825a77f](https://github.com/attune-io/attune/commit/825a77f913de4bfd03763f42ac827b7154c40635))
* **plugin:** show burst factor in explain output and improve CRD-missing error ([88e753c](https://github.com/attune-io/attune/commit/88e753c1373b02af89bb00a2fd96e56ac645b344))
* **webhook:** reject NaN and Inf in SLO guardrail threshold ([e978e35](https://github.com/attune-io/attune/commit/e978e35a25caa5c6b49c17846729c5aee265019a))

## [0.1.7](https://github.com/attune-io/attune/compare/v0.1.6...v0.1.7) (2026-05-29)


### Features

* add FIPS 140-3 compliance toggle ([f0406c5](https://github.com/attune-io/attune/commit/f0406c573b2b95ff417e943acd6468b119ca5378))


### Bug Fixes

* krew template indentation for addURIAndSha output ([0e3fa5f](https://github.com/attune-io/attune/commit/0e3fa5f9f007421f4de63d9395de2e2d982a5629))

## [0.1.6](https://github.com/attune-io/attune/compare/v0.1.5...v0.1.6) (2026-05-28)


### Bug Fixes

* krew-release-bot template uses unsupported PluginOwner/PluginRepo vars ([3a26c65](https://github.com/attune-io/attune/commit/3a26c6593931d6f708d005203a4a71d478d531b5))
* **release:** add Docker Hub login for Helm chart cosign signing ([76fdfce](https://github.com/attune-io/attune/commit/76fdfce16ba418c953e76789d6900569446e7b6f)), closes [#128](https://github.com/attune-io/attune/issues/128)
* remove unsupported ppc64le/s390x from krew manifest ([28de433](https://github.com/attune-io/attune/commit/28de4339aee61b752437e628231840fed1e6ebf1))
* SVG logo arc proportions, needle shape, and pivot position ([bee00fc](https://github.com/attune-io/attune/commit/bee00fc4f60e2f46d652a33dd4531038b766b150)), closes [#126](https://github.com/attune-io/attune/issues/126)
* SVG logo needle and pivot to match PNG reference ([bf47fca](https://github.com/attune-io/attune/commit/bf47fca848d907ed5107bd43b4a523c008151ce7)), closes [#126](https://github.com/attune-io/attune/issues/126)

## [0.1.5](https://github.com/attune-io/attune/compare/v0.1.4...v0.1.5) (2026-05-28)


### Features

* add Artifact Hub listing with verified publisher metadata ([9f72677](https://github.com/attune-io/attune/commit/9f72677ef3e1db0c478e4ac7dee8cdcee0fb90d1)), closes [#106](https://github.com/attune-io/attune/issues/106)
* enrich Helm chart metadata for Artifact Hub listing ([cf9bcc7](https://github.com/attune-io/attune/commit/cf9bcc72a038a4b3715eb4111f7a564098a52fa7))


### Bug Fixes

* add logo.jpg for Artifact Hub compatibility ([3c7b13b](https://github.com/attune-io/attune/commit/3c7b13b96abee314a4ace36fbf4a8164a433b8d3))
* remove logo.jpg, keep only PNG ([c4560b2](https://github.com/attune-io/attune/commit/c4560b2d558645a8533a348bd2818476af5e8d20))

## [0.1.4](https://github.com/attune-io/attune/compare/v0.1.3...v0.1.4) (2026-05-27)


### Features

* add arm/v7, ppc64le, and s390x architecture support ([bc3f814](https://github.com/attune-io/attune/commit/bc3f814283533990e4377c94c0f43750bd554aac))


### Bug Fixes

* use stable checksums filename for SLSA provenance ([6e5c151](https://github.com/attune-io/attune/commit/6e5c151989e8f6c99118dac5a29ef72126fbdd3d))

## [0.1.3](https://github.com/attune-io/attune/compare/v0.1.2...v0.1.3) (2026-05-27)


### Bug Fixes

* use tag refs for SLSA provenance reusable workflows ([d1ac09a](https://github.com/attune-io/attune/commit/d1ac09a6f604cfc51318d0d73a14d4947b657bc4))

## [0.1.2](https://github.com/attune-io/attune/compare/v0.1.1...v0.1.2) (2026-05-27)


### Features

* publish container image to Docker Hub for discoverability ([#102](https://github.com/attune-io/attune/issues/102)) ([9f8ffd5](https://github.com/attune-io/attune/commit/9f8ffd5fd1a1baa5e6d59b49ea46505c0bad94dd))

## [0.1.1](https://github.com/attune-io/attune/compare/v0.1.0...v0.1.1) (2026-05-27)


### Bug Fixes

* **ci:** pin all transitive pip dependencies with hashes ([#85](https://github.com/attune-io/attune/issues/85)) ([9cafc42](https://github.com/attune-io/attune/commit/9cafc4221dd6b3fa14ea1a15479e70f14a9d0611))
* convert logo from JPG to PNG with transparent corners ([#43](https://github.com/attune-io/attune/issues/43)) ([fcb3b23](https://github.com/attune-io/attune/commit/fcb3b23355ee934f7e6e9b9cee89cef89c5ca209))
* correct hallucinated email in artifacthub-repo.yml ([#56](https://github.com/attune-io/attune/issues/56)) ([4a50290](https://github.com/attune-io/attune/commit/4a50290e156723339fea0a7cf91e591faebc5aea))
* e2e nightly RealisticLoad timeout + safe cache keys for secrets (no SHA256) ([#44](https://github.com/attune-io/attune/issues/44)) ([2bed71a](https://github.com/attune-io/attune/commit/2bed71a0fcb58a241b17385d463ffd61070f183a))
* **e2e:** replace stress-ng with busybox CPU burn and update SECURITY.md ([#86](https://github.com/attune-io/attune/issues/86)) ([de76adc](https://github.com/attune-io/attune/commit/de76adc97cb994096f4ca6779b48b7dfd8c5da7f))
* **e2e:** resolve recommend-mode Chainsaw intermittent timeout ([#92](https://github.com/attune-io/attune/issues/92)) ([c50e2ac](https://github.com/attune-io/attune/commit/c50e2acdf288d2040d86d2bb653311db6c4d53a8))
* **e2e:** use explicit Command for stress-ng and add deployment diagnostics ([#83](https://github.com/attune-io/attune/issues/83)) ([c269cdf](https://github.com/attune-io/attune/commit/c269cdf908adc125bb0190bce5f2192bf666cb24))
* remove stress-ng --vm stressor from RealisticLoad E2E test ([#59](https://github.com/attune-io/attune/issues/59)) ([6b7efa9](https://github.com/attune-io/attune/commit/6b7efa9a39682680c4d8ff5d7d5cc17f55d35aca))
* scope workflow token permissions to job level for Scorecard ([#42](https://github.com/attune-io/attune/issues/42)) ([5251468](https://github.com/attune-io/attune/commit/52514682e36a307e1a0c4a235d0a76255888f79a))
* stabilize Chainsaw tests and add govulncheck to CI gate ([#95](https://github.com/attune-io/attune/issues/95)) ([011c8ad](https://github.com/attune-io/attune/commit/011c8adc56ee9c6a0e43cf2c13dfec27f18862f4))

## [0.1.0](https://github.com/attune-io/attune/releases/tag/v0.1.0) (2025-05-26)

### Added

- Support for Kubernetes 1.32 with `InPlacePodVerticalScaling` alpha feature gate; the operator now falls back to the deprecated `pod.Status.Resize` field for resize status on clusters without the 1.33+ pod conditions
- Top-level `safetyObservationPeriod` field on `UpdateStrategy` for configuring post-resize safety watch duration (default 5m, minimum 1m); takes precedence over `canary.observationPeriod` and works in all modes
- Early OOMKill and crash loop detection during safety observation period: critical events trigger immediate revert without waiting for the full observation period
- `kubectl attune explain` now displays the effective observation period with source tracking
- Configurable `rateWindow` field for CPU PromQL queries; no longer hardcoded to `[5m]`, now tracks `queryStep` by default
- Effective cooldown with backoff multiplier exposed in policy status
- Recommendation staleness detection with `LastDataTime` and `Stale` fields; stale recommendations block resize execution
- `StaleRecommendationsTotal` metric for tracking Prometheus degradation
- `ScheduleBlocked` status condition when outside the configured resize window
- `SCHEDULE` column in `kubectl attune status` output
- Per-policy namespace/name labels on `ReconcileDuration` metric
- Per-policy reconcile duration panel in Grafana dashboard (p99/p50 by namespace and policy)
- ReplicaSet as a supported target workload kind with adapter, RBAC, and Helm clusterrole
- Cross-namespace Secret reference rejection in webhook validation
- `AttuneHighRevertRate` PrometheusRule alert in Helm chart
- Configurable `burstSensitivity` per resource: controls how much burst detection inflates recommendations (default 0.1, set 0 to disable)
- Canary auto-promotion resets on spec change: editing a policy restarts the observation cycle so new configuration is re-validated
- `attune_burst_factor` Prometheus metric and Grafana dashboard panel showing burst detection multiplier per workload
- Burst detection now influences recommendations via logarithmic safety-margin boost
- Canary auto-promotion: when `autoPromote: true`, the operator automatically promotes to full fleet resize after the observation period passes without safety violations
- VPA conflict detection E2E test (Chainsaw scenario with inline CRD)
- OOMKill safety revert Go E2E test (uses stress-ng for reliable OOMKill trigger)
- Helm values schema validation (`values.schema.json`) for catching typos at install time
- Pending workloads column in `kubectl attune status` output
- Secret name and key context in Prometheus auth failure messages
- Go E2E tests for bearer-token Secret rotation and recommendations without live pods
- Structured-output test coverage for kubectl plugin (`-o json`, `-o yaml`)
- Documentation for running the full Go E2E suite locally
- V(1) debug log when a resize is skipped because the container is already at the target resources
- **Initial sizing webhook**: Mutating admission webhook sets pod resource requests/limits at creation time based on existing AttunePolicy recommendations, eliminating the "deploy with bad defaults" gap. Requires namespace label `attune.io/initial-sizing=enabled` and `initialSizing: true` on the policy. Safety: `failurePolicy: Ignore`, confidence threshold 0.5, stale check.
- **Directional change caps**: `maxIncreasePercent` (default 50%) and `maxDecreasePercent` (default 30%) in ResourceConfig for asymmetric per-step caps (memory decreases are riskier than CPU increases)
- **Memory-from-CPU derivation**: `memoryFromCpuRatio` in ResourceConfig derives memory recommendation from CPU (e.g., `"2.0"` for JVM heap-bound workloads), skipping Prometheus memory queries
- Wizard `create` and `promote` flows now prompt for initial sizing when mode is Auto, OneShot, or Canary
- **SLO-based guardrails**: `updateStrategy.sloGuardrails[]` defines application-level PromQL checks (latency, error rate) evaluated after each resize during the safety observation period. Breaching a threshold triggers automatic revert. Supports template variables for namespace, workload, and pod name.
- **VPA recommendation consumption**: `metricsSource.vpa` consumes existing VerticalPodAutoscaler recommendations as an alternative to Prometheus queries, bridging VPA-only clusters into Attune's in-place resize engine
- **GitOps diff command**: `kubectl attune diff` outputs resource change recommendations in YAML diff format for GitOps workflows (ArgoCD, Flux). Supports `-o yaml` structured output.
- **spec.paused**: Boolean field on `AttunePolicySpec` that halts all reconciliation (metrics collection, recommendations, resizes) without reverting existing resizes. The operator sets `Ready=False` with `reason=Paused`. Modeled after Prometheus Operator and Flux `spec.suspend`.
- **Webhook warnings for nonsensical config**: 13 admission-time warnings detect ineffective settings (e.g., canary config in non-canary mode, SLO guardrails with VPA source, resize-only settings in Observe/Recommend mode)
- **Runtime K8s events**: 31 warning/event types (up from 3) for silent controller behaviors: `StaleRecommendation`, `CooldownActive`, `HPAConflict`, `VPAConflict`, `ConfigClamped`, `ExportFailed`, `ResizeSkipped`, `BudgetExhausted`, and more. All recurring events use 1-hour deduplication to prevent log spam.
- **Warning suppression**: `attune.io/suppress-warnings` annotation accepts a comma-separated list of event reasons to suppress (e.g., `HPAConflict,ConfigClamped`)

### Changed

- **BREAKING**: `safetyMargin` field renamed to `overhead` with percentage semantics. Old multiplier values must be converted: `(old - 1) * 100` (e.g., `safetyMargin: "1.2"` becomes `overhead: "20"`). Defaults changed from `"1.2"`/`"1.3"` to `"20"`/`"30"`. Validation bounds changed from `(0, 10.0]` to `[0, 900]`.
- **BREAKING**: `maxCpuChangePercent` and `maxMemoryChangePercent` moved from `updateStrategy` to `cpu`/`memory` as `maxChangePercent`. Groups all per-resource recommendation parameters in one place.
- **BREAKING**: `updateStrategy.mode` field renamed to `updateStrategy.type` to align with Kubernetes core conventions
- **BREAKING**: `bounds.min`/`bounds.max` renamed to `minAllowed`/`maxAllowed`, `InPlaceOrEvict` renamed to `InPlaceOrRecreate`, `excludeContainers` renamed to `excludedContainers`
- Shorter requeue interval during data collection phase for faster initial recommendation generation
- `canary.percentage` CRD minimum changed from 0 to 1 (a 0% canary is meaningless)
- `rateWindow` is inheritable via `AttuneDefaults` and `AttuneNamespaceDefaults`
- Deployment-owned ReplicaSets are filtered from target discovery to prevent double-resizing
- Reconcile predicate filters out self-triggered status and metadata updates, reducing kube-apiserver load by eliminating 2-3x reconcile amplification per cycle
- Recommendations no longer require live pods; historical Prometheus data is sufficient for recommend-only flows
- Secret-backed bearer tokens are refreshed on every reconcile instead of being cached until TTL expiry
- Collector cache identity uses hashed token values instead of plain presence markers
- Extracted `buildCollectorOptions` helper from the main `Reconcile` method
- Documentation now clarifies that `minimumDataPoints` counts Prometheus range-query samples, so wall-clock recommendation timing depends on `queryStep`
- Reserved Prometheus query parameters (`query`, `start`, `end`, `step`, `time`, `timeout`) are now rejected so operator-managed request keys cannot be overridden

### Fixed

- `golang.org/x/net` updated to v0.55.0 to fix GO-2026-5026 (Punycode validation vulnerability in `idna`)
- Trivy image scan CI failure on runners without BuildKit/buildx; the step now strips BuildKit-only Dockerfile directives and builds natively with the legacy builder
- `make docker-build` now sets `DOCKER_BUILDKIT=1` so the Dockerfile's `--platform=$BUILDPLATFORM` resolves on legacy Docker CLIs
- `kubectl attune explain` was missing `safetyObservationPeriod` merge from namespace/cluster defaults, showing wrong effective value
- `StaleRecommendationsTotal` metric label mismatch between registration and increment
- E2E test flakes: OOMKill timeout, GuaranteedQoS queryStep, ScaleUp timeout, Chainsaw poll intervals, rateWindow regression with short queryStep
- Status race condition where concurrent reconciles could reset `status.workloads.resized` to 0 after a successful resize; Resized count is now derived from resize history entries which survive optimistic concurrency conflicts
- `attune_throttle_deferred_total` metric now appears in the Grafana dashboard (was the only unvisualized operator metric)
- `AttuneNamespaceDefaults` CRD missing from `config/crd/kustomization.yaml`; kustomize deployments now include it
- Bearer-token cache prefix collision when one Prometheus address is a prefix of another
- `make test-local` now cleans up the k3d cluster even on mid-run failures
- Gitleaks PATH resolution on self-hosted runners
- `prometheus-unreachable` E2E test now accepts either `InsufficientData` or `PrometheusUnavailable` reason, fixing a flake where the first reconcile sets one reason and subsequent reconciles set another
- RevertPod now retries on 409 Conflict (matching ResizePod); previously a conflict during revert left the pod at unsafe resource levels until the next reconcile
- Datadog and CloudWatch collector caches now share the same TTL eviction, capacity bounds, and race-safe LoadOrStore as the Prometheus collector cache; previously they could leak memory and create duplicate collectors
- Startup boost expiry pre-check now includes memory values, preventing node allocatable safety check bypass when namespaces have memory LimitRange constraints
- Annotation cleanup in safety observation now retries on 409 Conflict (up to 3 attempts), matching the persistResizeAnnotations retry pattern
- Multi-container sequential resize: annotation persist now retries on 409 Conflict instead of reverting the second container
- Memory limit clamp for K8s v1.33: in-place memory limit decreases are skipped when the container's resize policy is `NotRequired`, preventing API server rejection
- Guaranteed QoS preservation with memory limit clamp: the clamp is applied before the QoS check so that Guaranteed pods are not incorrectly resized into Burstable
- `helm-unittest` download now uses dynamic OS/arch detection instead of hardcoded `linux-amd64`
- OOMKill E2E test: `RestartContainer` memory resize policy hides OOM evidence by overwriting `LastTerminationState` on resize-induced restarts; test now uses `NotRequired` policy
- Safety revert path now applies K8s v1.33 memory limit clamp (`ClampMemoryLimitForPolicy`), preventing revert failures when memory limits would decrease with `NotRequired` resize policy
- CI image builds switched from Docker/BuildKit to `ko`, eliminating Docker daemon dependency and containerd storage race conditions on macOS self-hosted runners
- k3d image import retry loops with pre-cleanup for macOS containerd storage flakes
- Confidence factor formula `(1+M/C)^E` produced a 4x multiplier at maximum confidence (7 days of data), inflating all recommendations well beyond the user's configured overhead. A workload with P95=200m and `overhead: "20"` converged to ~960m instead of the expected ~240m. Replaced with `1 + M*(1-C)^E` which gives factor=1.0 at full confidence and up to 1.8x at minimum confidence.
- `memoryFromCpuRatio` values above 10.0 (e.g., `"16.0"` for in-memory databases) were silently rejected by the shared `parseFloat64` parser, disabling the feature without any error or warning. The ratio now uses a dedicated parser with a 1000.0 ceiling.
