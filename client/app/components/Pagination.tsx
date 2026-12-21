interface PaginationProps {
  page: number;
  hasNextPage: boolean;
  onPrev: () => void;
  onNext: () => void;
}

export default function Pagination({
  page,
  hasNextPage,
  onPrev,
  onNext,
}: PaginationProps) {
  return (
    <div className="flex gap-15 mx-auto">
      <button className="default" onClick={onPrev} disabled={page <= 1}>
        Prev
      </button>
      <button className="default" onClick={onNext} disabled={!hasNextPage}>
        Next
      </button>
    </div>
  );
}
