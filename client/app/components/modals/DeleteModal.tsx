import { deleteItem } from "api/api";
import { AsyncButton } from "../AsyncButton";
import { Modal } from "./Modal";
import { useNavigate } from "react-router";
import { useState } from "react";
import SubHeader from "../primitives/SubHeader";

interface Props {
  open: boolean;
  setOpen: Function;
  title: string;
  id: number;
  type: string;
}

export default function DeleteModal({ open, setOpen, title, id, type }: Props) {
  const [loading, setLoading] = useState(false);
  const navigate = useNavigate();

  const doDelete = () => {
    setLoading(true);
    deleteItem(type.toLowerCase(), id)
      .then((r) => {
        if (r.ok) {
          setOpen(false);
          if (window.history.state?.idx > 0) {
            navigate(-1);
          } else {
            navigate("/", { replace: true });
          }
        } else {
          console.log(r);
        }
      })
      .catch((err) => {
        console.log(err);
      })
      .finally(() => {
        setLoading(false);
      });
  };

  return (
    <Modal isOpen={open} onClose={() => setOpen(false)}>
      <SubHeader>Delete "{title}"?</SubHeader>
      <p>This action is irreversible!</p>
      <div className="flex flex-col mt-3 items-center">
        <AsyncButton loading={loading} onClick={doDelete} danger>
          Yes, Delete It
        </AsyncButton>
      </div>
    </Modal>
  );
}
