---
name: owasp-api-top10
description: api-recon 등으로 수집한 API 목록을 OWASP API Security Top 10(2023) 기준으로 점검하는 skill. REST·GraphQL API 진단을 할 때 사용합니다.
---

# OWASP API Security Top 10 점검

API 목록이 없으면 먼저 `api-recon` skill 이나 `katana`·`ffuf`(`/usr/share/wordlists/api-endpoints.txt`)로 엔드포인트를 모읍니다. 요청 속도는 초당 10건 이하로 유지하고, 삭제·초기화 계열 API 는 호출하지 않습니다.

## 항목별 확인

| 항목 | 확인할 것 | 참고 skill·도구 |
|---|---|---|
| API1 객체 수준 인가 실패(BOLA) | 다른 사용자 객체 ID 로 조회 | `authz-idor-check` |
| API2 인증 실패 | 인증 없이 호출, 토큰 위조·만료, 로그인 시도 제한 | `jwt-session-check` |
| API3 객체 속성 수준 인가 실패 | 응답에 불필요한 필드(비밀번호 해시, 내부 플래그)가 있는지, 요청 본문에 `role`·`balance` 같은 필드를 추가하면 반영되는지(자기 계정만) | |
| API4 무제한 자원 소비 | `limit`·`size`·`pageSize` 를 크게 줬을 때 제한이 있는지(값 1개로만 확인, 반복 금지) | |
| API5 기능 수준 인가 실패 | 일반 사용자로 관리자 API 호출, HTTP 메서드 바꾸기(GET→PUT 은 자기 데이터에만) | `authz-idor-check` |
| API6 민감한 업무 흐름 무제한 접근 | 쿠폰·인증번호·가입 등 흐름에 횟수 제한이 있는지(3회 이내로 확인) | |
| API7 SSRF | URL 입력 파라미터 | `upload-ssrf-check` |
| API8 보안 설정 오류 | CORS(`Origin` 임의 값 반사 + 자격 증명 허용), 오류 메시지의 스택 노출, 불필요한 메서드, 보안 헤더 | `nuclei -tags misconfig,cors` |
| API9 부적절한 인벤토리 관리 | `/v1` 과 `/v2`, `/api/internal`, `/swagger`, `/api-docs`, GraphQL introspection 이 열려 있는지 | `nuclei -tags exposure,swagger,graphql` |
| API10 안전하지 않은 외부 API 사용 | 외부 API 응답을 검증 없이 쓰는 흔적(설정·문서 노출 위주로만 확인) | |

## GraphQL 추가 확인

- introspection 쿼리 허용 여부, 오류 메시지의 필드 제안(suggestion)
- 쿼리 깊이·별칭(alias) 제한 여부는 작은 쿼리 1회로만 확인합니다.

## 보고

- 항목 번호(API1~API10)를 제목에 붙여 `report_finding`으로 보고하고, 요청·응답 대조를 근거로 넣습니다.
- 점검하지 못한 항목과 이유(계정 없음, 기능 없음, 범위 밖)를 마지막에 표로 남깁니다.
