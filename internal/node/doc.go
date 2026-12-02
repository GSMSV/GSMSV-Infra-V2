// Package node는 Infra가 맡은 Proxmox 노드의 현황과 노드에 실제로 있는 VM을 준다 (내부 API 13.8).
//
// 노드의 여유(할당 기준)는 계산하지 않는다. 할당 합계와 상한은 Server가 정한다 (경계 4장 레드라인).
package node
